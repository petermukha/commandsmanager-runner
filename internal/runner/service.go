package runner

import (
	"context"
	"errors"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/petermukha/commandsmanager-runner/execution"
)

const (
	deliveryPhase  = "delivery"
	authorizePhase = "authorizing"
	intentPhase    = "launch-intent"
	resultPhase    = "result"
)

var (
	ErrUncertain  = errors.New("an uncertain launch requires local reconciliation")
	ErrCredential = errors.New("Runner credential rejected. Re-enrollment is required.")
)

type attempt struct {
	Lease  string  `json:"lease"`
	Phase  string  `json:"phase"`
	Job    *Job    `json:"job,omitempty"`
	Result *Result `json:"result,omitempty"`
}

type HistoryEntry struct {
	JobID string `json:"jobId"`
	ActionRef
	Result
	FinishedAt time.Time        `json:"finishedAt"`
	Output     execution.Output `json:"output,omitempty"`
}

type journal struct {
	RunnerID    string          `json:"runnerId"`
	WorkspaceID string          `json:"workspaceId"`
	Active      *attempt        `json:"active,omitempty"`
	Seen        map[string]bool `json:"seen"`
	History     []HistoryEntry  `json:"history"`
}

type Status struct {
	RunnerID    string `json:"runnerId"`
	WorkspaceID string `json:"workspaceId"`
	Origin      string `json:"origin"`
	Dev         bool   `json:"dev"`
	Phase       string `json:"phase"`
	JobID       string `json:"jobId,omitempty"`
}

func newJournal(identity Identity) *journal {
	return &journal{RunnerID: identity.RunnerID, WorkspaceID: identity.WorkspaceID,
		Seen: make(map[string]bool), History: make([]HistoryEntry, 0)}
}

func (s *State) loadJournal(identity Identity) (*journal, error) {
	var data journal
	if err := s.read("journal.json", &data); err != nil {
		return nil, errors.New("could not load the enrolled Runner journal")
	}
	if data.RunnerID != identity.RunnerID || data.WorkspaceID != identity.WorkspaceID || data.Seen == nil || len(data.History) > historyLimit {
		return nil, errors.New("journal does not match the Runner identity")
	}
	if a := data.Active; a != nil {
		if !idPattern.MatchString(a.Lease) || (a.Job == nil) != (a.Phase == deliveryPhase) ||
			(a.Result != nil) != (a.Phase == resultPhase) ||
			!slices.Contains([]string{deliveryPhase, authorizePhase, intentPhase, resultPhase}, a.Phase) {
			return nil, errors.New("invalid journal state")
		}
		if a.Job != nil && (!idPattern.MatchString(a.Job.ID) || a.Job.RunnerID != identity.RunnerID ||
			a.Job.WorkspaceID != identity.WorkspaceID || a.Job.LeaseID != a.Lease) {
			return nil, errors.New("invalid journal job binding")
		}
	}
	return &data, nil
}

func (s *State) Status() (Status, error) {
	record, err := s.identity()
	if err != nil {
		return Status{}, err
	}
	data, err := s.loadJournal(record.Identity)
	if err != nil {
		return Status{}, err
	}
	status := Status{record.RunnerID, record.WorkspaceID, record.Origin, record.Dev, "idle", ""}
	if data.Active != nil {
		status.Phase = data.Active.Phase
		if data.Active.Job != nil {
			status.JobID = data.Active.Job.ID
		}
	}
	return status, nil
}

func (s *State) History() ([]HistoryEntry, error) {
	record, err := s.identity()
	if err != nil {
		return nil, err
	}
	data, err := s.loadJournal(record.Identity)
	if err != nil {
		return nil, err
	}
	return data.History, nil
}

func (s *State) Reconcile(jobID string) error {
	lock, err := s.lock("journal")
	if err != nil {
		return err
	}
	defer lock.Close()
	record, err := s.identity()
	if err != nil {
		return err
	}
	data, err := s.loadJournal(record.Identity)
	if err != nil {
		return err
	}
	if data.Active == nil || data.Active.Phase != intentPhase || data.Active.Job.ID != jobID {
		return errors.New("no uncertain launch with that ID")
	}
	data.remember(*data.Active.Job, Result{Status: "unknown"}, execution.Output{})
	data.Active = nil
	return s.write("journal.json", data)
}

func (j *journal) remember(job Job, result Result, output execution.Output) {
	j.Seen[job.ID] = true
	j.History = append(j.History, HistoryEntry{job.ID, job.ActionRef, result, time.Now().UTC(), output})
	if extra := len(j.History) - historyLimit; extra > 0 {
		j.History = slices.Delete(j.History, 0, extra)
	}
}

type durableError struct{ error }

type service struct {
	state            *State
	api              *api
	data             *journal
	log              io.Writer
	localSnapshot    []ActionRef
	approvalSnapshot []ActionRef
	nextApprovals    time.Time
}

func (s *State) Run(ctx context.Context, dev bool, log io.Writer) error {
	if os.Geteuid() == 0 {
		return errors.New("run the service as a dedicated non-root user")
	}
	lock, err := s.lock("journal")
	if err != nil {
		return err
	}
	defer lock.Close()
	record, err := s.identity()
	if err != nil {
		return err
	}
	if record.Dev != dev {
		return errors.New("service mode must match enrollment mode")
	}
	data, err := s.loadJournal(record.Identity)
	if err != nil {
		return err
	}
	worker := service{state: s, api: newAPI(record.Origin, record.Identity), data: data, log: log}
	return worker.run(ctx)
}

func (s *service) run(ctx context.Context) error {
	backoff := time.Second
	for ctx.Err() == nil {
		err := s.step(ctx)
		var failedWrite durableError
		if errors.As(err, &failedWrite) || errors.Is(err, ErrUncertain) {
			return err
		}
		if hasStatus(err, 401) {
			return ErrCredential
		}
		if ctx.Err() != nil {
			return nil
		}
		pause := 5 * time.Second
		if err != nil {
			io.WriteString(s.log, "Runner request failed. Retrying with the existing journal state.\n")
			pause = backoff
			backoff = min(backoff*2, 15*time.Second)
		} else {
			backoff = time.Second
		}
		wait(ctx, jitter(pause))
	}
	return nil
}

func jitter(period time.Duration) time.Duration {
	return period*9/10 + time.Duration(rand.Int64N(int64(period/5)))
}

func wait(ctx context.Context, period time.Duration) {
	timer := time.NewTimer(max(0, period))
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (s *service) save() error {
	if err := s.state.write("journal.json", s.data); err != nil {
		return durableError{errors.New("could not persist job journal")}
	}
	return nil
}

func (s *service) step(ctx context.Context) error {
	if s.data.Active != nil {
		switch s.data.Active.Phase {
		case intentPhase:
			return ErrUncertain
		case authorizePhase:
			// A process can only start after a durable launch intent. This job
			// may have been authorized, but it never reached that barrier.
			return s.finish(Result{Status: "rejected"}, execution.Output{})
		case resultPhase:
			return s.sendResult(ctx)
		}
	}
	if err := s.publishApprovals(ctx); err != nil {
		return err
	}
	if s.data.Active == nil {
		s.data.Active = &attempt{Lease: newLease(), Phase: deliveryPhase}
		if err := s.save(); err != nil {
			return err
		}
	}

	active := s.data.Active
	sent := time.Now()
	job, err := s.api.poll(ctx, active.Lease)
	if err != nil {
		// 409 can reject an existing claim. Read that exact lease again until
		// the service returns its final state or an empty delivery.
		return err
	}
	if job == nil {
		s.data.Active = nil
		return s.save()
	}
	active.Job = job
	if job.terminal() {
		if !s.data.Seen[job.ID] {
			s.data.remember(*job, Result{job.Status, job.ExitCode, job.DurationMS}, execution.Output{})
		}
		s.data.Active = nil
		return s.save()
	}
	if job.Status != "claimed" {
		active.Phase = intentPhase
		if err := s.save(); err != nil {
			return err
		}
		return ErrUncertain
	}

	claimDeadline, claimErr := job.deadline(sent, 30)
	active.Phase = authorizePhase
	if s.data.Seen[job.ID] || claimErr != nil || *job.CancelRequested {
		return s.finish(Result{Status: "rejected"}, execution.Output{})
	}
	if _, err := s.program(*job); err != nil {
		return s.finish(Result{Status: "rejected"}, execution.Output{})
	}
	if err := s.save(); err != nil {
		return err
	}
	claimContext, cancel := context.WithDeadline(ctx, claimDeadline)
	permit, deadline, err := s.api.authorize(claimContext, *job)
	cancel()
	if err != nil {
		saveErr := s.finish(Result{Status: "rejected"}, execution.Output{})
		if saveErr != nil {
			return saveErr
		}
		return err
	}

	// Serialize the final policy check and launch with an explicit local revoke.
	// Only captured, verified bytes are passed to the process engine.
	lock, err := s.state.lock("approvals")
	if err != nil {
		return s.finish(Result{Status: "rejected"}, execution.Output{})
	}
	program, err := s.program(*job)
	if err != nil {
		lock.Close()
		return s.finish(Result{Status: "rejected"}, execution.Output{})
	}
	active.Phase = intentPhase
	if err := s.save(); err != nil {
		lock.Close()
		return err
	}
	if ctx.Err() != nil || !time.Now().Before(deadline) {
		lock.Close()
		return s.finish(Result{Status: "rejected"}, execution.Output{})
	}
	processContext, stop := context.WithCancel(ctx)
	defer stop()
	process, err := program.StartBefore(processContext, deadline)
	lock.Close()
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return s.finish(Result{Status: "rejected"}, execution.Output{})
	}
	if err != nil {
		return ErrUncertain
	}
	return s.follow(ctx, permit, deadline, process, stop)
}

func (s *service) publishApprovals(ctx context.Context) error {
	approvals, err := s.state.approvals()
	if err != nil {
		return durableError{errors.New("could not read local allowlist")}
	}
	local := make([]ActionRef, 0, len(approvals))
	for action, approval := range approvals {
		ref := ActionRef{ActionID: action, Revision: approval.Revision}
		if _, err := approval.program(s.data.WorkspaceID, ref); err == nil {
			local = append(local, ref)
		}
	}
	slices.SortFunc(local, func(a, b ActionRef) int { return strings.Compare(a.ActionID, b.ActionID) })
	freshReport := time.Now().Before(s.nextApprovals)
	if freshReport && slices.Equal(local, s.localSnapshot) {
		return nil
	}

	for attempt := range 2 {
		drafts, err := s.api.drafts(ctx)
		if err != nil {
			return err
		}
		current := make(map[ActionRef]bool, len(drafts))
		for _, draft := range drafts {
			if draft.Status != "stale" {
				current[draft.ActionRef] = true
			}
		}
		refs := make([]ActionRef, 0, len(drafts))
		for _, ref := range local {
			if current[ref] {
				refs = append(refs, ref)
			}
		}
		if attempt == 0 && freshReport && slices.Equal(refs, s.approvalSnapshot) {
			s.localSnapshot = local
			return nil
		}
		err = s.api.approvals(ctx, refs)
		if hasStatus(err, 404, 409) {
			continue
		}
		if err != nil {
			return err
		}
		s.localSnapshot = local
		s.approvalSnapshot = refs
		s.nextApprovals = time.Now().Add(time.Minute)
		return nil
	}

	// The catalog changed again. Keep the last accepted report and let the
	// server check assignments for each job while we retry on the next poll.
	io.WriteString(s.log, "Assigned actions changed during approval sync. Retrying on the next poll.\n")
	return nil
}

func (s *service) program(job Job) (execution.Program, error) {
	approvals, err := s.state.approvals()
	if err != nil {
		return execution.Program{}, err
	}
	return approvals[job.ActionID].program(job.WorkspaceID, job.ActionRef)
}

func (s *service) follow(ctx context.Context, job Job, deadline time.Time, process *execution.Process, stop context.CancelFunc) error {
	var credentialErr error
watch:
	for {
		select {
		case <-ctx.Done():
			stop()
			break watch
		case <-process.Done():
			break watch
		default:
		}
		if !time.Now().Before(deadline) {
			stop()
			break
		}
		callContext, cancel := context.WithDeadline(ctx, deadline)
		response, renewed, err := s.api.report(callContext, job, Result{Status: "running"})
		cancel()
		switch {
		case hasStatus(err, 401, 404, 409):
			if hasStatus(err, 401) {
				credentialErr = err
			}
			stop()
			break watch
		case err == nil && time.Now().Before(deadline):
			deadline = renewed
			if *response.CancelRequested {
				stop()
				break watch
			}
		case !time.Now().Before(deadline):
			stop()
			break watch
		}
		pause := jitter(5 * time.Second)
		if err != nil {
			pause = jitter(time.Second)
		}
		timer := time.NewTimer(max(0, min(pause, time.Until(deadline))))
		select {
		case <-process.Done():
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
	}
	result := process.Wait()
	if result.Error != "" {
		return ErrUncertain
	}
	if err := s.finish(wireResult(result), process.Output()); err != nil {
		return err
	}
	if credentialErr != nil {
		return credentialErr
	}
	if ctx.Err() == nil {
		return s.sendResult(ctx)
	}
	return nil
}

func wireResult(result execution.Result) Result {
	state := string(result.Status)
	if result.Status == execution.TimedOut {
		state = "timed_out"
	}
	value := Result{Status: state}
	if result.ExitCode != nil && *result.ExitCode >= math.MinInt32 && *result.ExitCode <= math.MaxInt32 {
		exit := int32(*result.ExitCode)
		value.ExitCode = &exit
	}
	if result.Duration >= 0 && result.Duration <= time.Hour {
		duration := int(result.Duration.Milliseconds())
		value.DurationMS = &duration
	}
	return value
}

func (s *service) finish(result Result, output execution.Output) error {
	active := s.data.Active
	active.Phase, active.Result = resultPhase, &result
	if !s.data.Seen[active.Job.ID] {
		s.data.remember(*active.Job, result, output)
	}
	return s.save()
}

func (s *service) sendResult(ctx context.Context) error {
	active := s.data.Active
	_, _, err := s.api.report(ctx, *active.Job, *active.Result)
	if err != nil && !hasStatus(err, 404, 409) {
		return err
	}
	s.data.Active = nil
	return s.save()
}
