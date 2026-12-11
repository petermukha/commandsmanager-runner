package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const devOrigin = "http://127.0.0.1:8081"

var (
	idPattern         = regexp.MustCompile(`^[a-f0-9]{32}$`)
	revisionPattern   = regexp.MustCompile(`^[a-f0-9]{64}$`)
	enrollmentPattern = regexp.MustCompile(`^enr_[a-f0-9]{64}$`)
	bearerPattern     = regexp.MustCompile(`^rnr_[a-f0-9]{64}$`)
	accountPattern    = regexp.MustCompile(`^[1-9][0-9]{0,9}$`)
)

type Identity struct {
	RunnerID    string `json:"runnerId"`
	WorkspaceID string `json:"workspaceId"`
	Credential  string `json:"credential"`
}

type enrollment struct {
	Identity
	Origin string `json:"origin"`
	Dev    bool   `json:"dev"`
}

type ActionRef struct {
	ActionID string `json:"actionId"`
	Revision string `json:"revision"`
}

type Job struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspaceId"`
	RunnerID    string `json:"runnerId"`
	RequesterID string `json:"requesterId"`
	ActionRef
	Status          string     `json:"status"`
	CancelRequested *bool      `json:"cancelRequested"`
	CreatedAt       int64      `json:"createdAt"`
	ExpiresAt       int64      `json:"expiresAt"`
	FinishedAt      *int64     `json:"finishedAt"`
	ExitCode        *int32     `json:"exitCode"`
	DurationMS      *int       `json:"durationMs"`
	LeaseID         string     `json:"leaseId"`
	LeaseExpiresAt  *int64     `json:"leaseExpiresAt"`
	ServerTime      int64      `json:"serverTime"`
	Parameters      []struct{} `json:"parameters"`
	StartAuthorized *bool      `json:"startAuthorized,omitempty"`
}

var terminals = []string{"succeeded", "failed", "cancelled", "timed_out", "rejected", "expired", "unknown"}

func (j Job) terminal() bool { return slices.Contains(terminals, j.Status) }

func (j Job) matches(prior Job) bool {
	return j.ID == prior.ID && j.WorkspaceID == prior.WorkspaceID && j.RunnerID == prior.RunnerID &&
		j.RequesterID == prior.RequesterID && j.ActionRef == prior.ActionRef && j.LeaseID == prior.LeaseID &&
		j.CreatedAt == prior.CreatedAt && j.ExpiresAt == prior.ExpiresAt
}

type Result struct {
	Status     string `json:"status"`
	ExitCode   *int32 `json:"exitCode,omitempty"`
	DurationMS *int   `json:"durationMs,omitempty"`
}

type api struct {
	origin   string
	identity Identity
	client   *http.Client
}

type httpStatus int

func (s httpStatus) Error() string { return fmt.Sprintf("API returned HTTP %d", s) }

func hasStatus(err error, codes ...int) bool {
	var status httpStatus
	return errors.As(err, &status) && slices.Contains(codes, int(status))
}

func normalizeOrigin(origin string, dev bool) (string, error) {
	if dev {
		if origin != "" && origin != devOrigin {
			return "", errors.New("development mode uses the fixed loopback API")
		}
		return devOrigin, nil
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || strings.Contains(origin, "#") || (u.Path != "" && u.Path != "/") ||
		u.RawPath != "" || u.Opaque != "" {
		return "", errors.New("provide an HTTPS origin without credentials, path, query or fragment")
	}
	return "https://" + u.Host, nil
}

func newAPI(origin string, identity Identity) *api {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &api{origin: origin, identity: identity, client: &http.Client{
		Transport: transport, Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (a *api) post(ctx context.Context, route, bearer string, payload, output any, status int) (bool, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return false, errors.New("could not encode request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.origin+"/api/v2/runner"+route, bytes.NewReader(body))
	if err != nil {
		return false, errors.New("could not build request")
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	response, err := a.client.Do(req)
	if err != nil {
		return false, errors.New("API request failed")
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNoContent && route == "/poll" {
		return false, nil
	}
	if response.StatusCode != status {
		return false, httpStatus(response.StatusCode)
	}
	if output == nil {
		return true, nil
	}
	limit := int64(32 * 1024)
	if route == "/drafts" {
		limit = 4 * 1024 * 1024
	}
	if err := decode(response.Body, limit, output); err != nil {
		return false, errors.New("invalid API response")
	}
	return true, nil
}

func decode(reader io.Reader, limit int64, output any) error {
	raw, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil || int64(len(raw)) > limit || !utf8.Valid(raw) {
		return errors.New("invalid or oversized JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(output); err != nil || decoder.Decode(new(any)) != io.EOF {
		return errors.New("invalid JSON")
	}
	return nil
}

func (a *api) enroll(ctx context.Context, credential string) (Identity, error) {
	var identity Identity
	_, err := a.post(ctx, "/enroll", credential, struct{}{}, &identity, http.StatusCreated)
	if err == nil && (!idPattern.MatchString(identity.RunnerID) || !idPattern.MatchString(identity.WorkspaceID) ||
		!bearerPattern.MatchString(identity.Credential)) {
		err = errors.New("invalid enrollment response")
	}
	return identity, err
}

func (a *api) approvals(ctx context.Context, actions []ActionRef) error {
	_, err := a.post(ctx, "/approvals", a.identity.Credential, struct {
		Actions []ActionRef `json:"actions"`
	}{actions}, nil, http.StatusNoContent)
	return err
}

type leaseRequest struct {
	LeaseID string `json:"leaseId"`
}

func (a *api) poll(ctx context.Context, lease string) (*Job, error) {
	var job Job
	present, err := a.post(ctx, "/poll", a.identity.Credential, leaseRequest{lease}, &job, http.StatusOK)
	if err != nil || !present {
		return nil, err
	}
	if err := a.validate(job, lease); err != nil {
		return nil, err
	}
	if job.StartAuthorized != nil {
		return nil, errors.New("unexpected permit in delivery")
	}
	return &job, nil
}

func (a *api) authorize(ctx context.Context, claimed Job) (Job, time.Time, error) {
	started := time.Now()
	var permit Job
	_, err := a.post(ctx, "/jobs/"+claimed.ID+"/authorize", a.identity.Credential,
		leaseRequest{claimed.LeaseID}, &permit, http.StatusOK)
	if err != nil {
		return Job{}, time.Time{}, err
	}
	if a.validate(permit, claimed.LeaseID) != nil || !permit.matches(claimed) || permit.Status != "authorized" ||
		permit.StartAuthorized == nil || !*permit.StartAuthorized || *permit.CancelRequested {
		return Job{}, time.Time{}, errors.New("invalid start permit")
	}
	deadline, err := permit.deadline(started, 15)
	return permit, deadline, err
}

func (a *api) report(ctx context.Context, job Job, result Result) (Job, time.Time, error) {
	started := time.Now()
	var response Job
	payload := struct {
		leaseRequest
		Result
	}{leaseRequest{job.LeaseID}, result}
	_, err := a.post(ctx, "/jobs/"+job.ID+"/report", a.identity.Credential, payload, &response, http.StatusOK)
	if err != nil {
		return Job{}, time.Time{}, err
	}
	if a.validate(response, job.LeaseID) != nil || !response.matches(job) || response.StartAuthorized != nil ||
		response.Status != result.Status || !equalNullable(response.ExitCode, result.ExitCode) ||
		!equalNullable(response.DurationMS, result.DurationMS) {
		return Job{}, time.Time{}, errors.New("invalid job acknowledgement")
	}
	if result.Status == "running" {
		deadline, err := response.deadline(started, 30)
		return response, deadline, err
	}
	return response, time.Time{}, nil
}

func equalNullable[T comparable](left, right *T) bool {
	return (left == nil && right == nil) || (left != nil && right != nil && *left == *right)
}

func (a *api) validate(job Job, lease string) error {
	active := slices.Contains([]string{"claimed", "authorized", "running"}, job.Status)
	if !idPattern.MatchString(job.ID) || job.RunnerID != a.identity.RunnerID || job.WorkspaceID != a.identity.WorkspaceID ||
		job.LeaseID != lease || !idPattern.MatchString(job.ActionID) || !revisionPattern.MatchString(job.Revision) ||
		!accountPattern.MatchString(job.RequesterID) || job.CancelRequested == nil || job.Parameters == nil || len(job.Parameters) != 0 ||
		job.CreatedAt <= 0 || job.ExpiresAt <= job.CreatedAt || job.ExpiresAt-job.CreatedAt > 300 ||
		job.ServerTime < job.CreatedAt || (job.DurationMS != nil && (*job.DurationMS < 0 || *job.DurationMS > 3600000)) || (active && (job.LeaseExpiresAt == nil || job.FinishedAt != nil ||
		job.ExitCode != nil || job.DurationMS != nil)) || (!active && (!job.terminal() || job.LeaseExpiresAt != nil ||
		job.FinishedAt == nil || *job.FinishedAt < job.CreatedAt || *job.FinishedAt > job.ServerTime)) {
		return errors.New("invalid job identity or state")
	}
	return nil
}

// Start at the request's monotonic send time to subtract the complete round
// trip, then subtract a second for integer server timestamps.
func (j Job) deadline(sent time.Time, limit int64) (time.Time, error) {
	if j.LeaseExpiresAt == nil || *j.LeaseExpiresAt <= j.ServerTime || j.ServerTime < 0 {
		return time.Time{}, errors.New("lease expired")
	}
	seconds := *j.LeaseExpiresAt - j.ServerTime
	if seconds > limit || (j.Status != "running" && *j.LeaseExpiresAt > j.ExpiresAt) {
		return time.Time{}, errors.New("invalid lease window")
	}
	deadline := sent.Add(time.Duration(seconds-1) * time.Second)
	if !time.Now().Before(deadline) {
		return time.Time{}, errors.New("lease expired")
	}
	return deadline, nil
}
