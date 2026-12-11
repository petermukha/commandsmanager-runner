package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var (
	testIdentity = Identity{strings.Repeat("a", 32), strings.Repeat("b", 32), "rnr_" + strings.Repeat("c", 64)}
	testAction   = ActionRef{strings.Repeat("d", 32), strings.Repeat("e", 64)}
	testJobID    = strings.Repeat("f", 32)
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func boolPointer(value bool) *bool { return &value }

func fixture(t *testing.T, script string) (*State, string, string) {
	t.Helper()
	root := t.TempDir()
	state, err := OpenState(filepath.Join(root, "state"), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.write("identity.json", enrollment{testIdentity, "https://fixture.example", false}); err != nil {
		t.Fatal(err)
	}
	if err := state.write("journal.json", newJournal(testIdentity)); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "fixture.sh")
	if err := os.WriteFile(file, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	return state, file, root
}

func worker(t *testing.T, state *State, transport roundTripFunc) *service {
	t.Helper()
	data, err := state.loadJournal(testIdentity)
	if err != nil {
		t.Fatal(err)
	}
	client := newAPI("https://fixture.example", testIdentity)
	client.client.Transport = transport
	return &service{state: state, data: data, api: client, log: io.Discard}
}

func envelope(status int, payload any) (*http.Response, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
}

func readPayload[T any](t *testing.T, req *http.Request) T {
	t.Helper()
	if req.Header.Get("Authorization") != "Bearer "+testIdentity.Credential || req.Method != "POST" {
		t.Fatal("invalid transport credential or method")
	}
	defer req.Body.Close()
	var value T
	if err := decode(req.Body, 16*1024, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func sampleJob(lease string) Job {
	now := time.Now().Unix()
	until := now + 30
	return Job{ID: testJobID, WorkspaceID: testIdentity.WorkspaceID, RunnerID: testIdentity.RunnerID, RequesterID: "42",
		ActionRef: testAction, Status: "claimed", CancelRequested: boolPointer(false), CreatedAt: now - 1, ExpiresAt: now + 299,
		LeaseID: lease, LeaseExpiresAt: &until, ServerTime: now, Parameters: []struct{}{}}
}

func authorization(claimed Job, seconds int64) Job {
	until := time.Now().Unix() + seconds
	claimed.Status, claimed.LeaseExpiresAt, claimed.StartAuthorized = "authorized", &until, boolPointer(true)
	claimed.ServerTime = time.Now().Unix()
	return claimed
}

func terminal(job Job, result Result) Job {
	now := time.Now().Unix()
	job.Status, job.FinishedAt, job.LeaseExpiresAt, job.StartAuthorized = result.Status, &now, nil, nil
	job.ServerTime, job.ExitCode, job.DurationMS = now, result.ExitCode, result.DurationMS
	return job
}

type reportBody struct {
	leaseRequest
	Result
}

func TestInterruptedDeliveryAndAuthorization(t *testing.T) {
	state, script, dir := fixture(t, "printf launched > marker")
	if _, err := state.Approve(testAction, script, "sh", dir, 10); err != nil {
		t.Fatal(err)
	}

	var lease string
	client := worker(t, state, func(req *http.Request) (*http.Response, error) {
		switch filepath.Base(req.URL.Path) {
		case "approvals":
			return envelope(204, nil)
		case "poll":
			lease = readPayload[leaseRequest](t, req).LeaseID
			data, err := state.loadJournal(testIdentity)
			if err != nil || data.Active == nil || data.Active.Lease != lease {
				t.Fatal("poll lease was not durable")
			}
			return nil, errors.New("lost claim response")
		default:
			t.Fatal("unexpected request")
			return nil, nil
		}
	})
	if err := client.step(context.Background()); err == nil {
		t.Fatal("expected interrupted delivery")
	}

	var job Job
	interrupted := worker(t, state, func(req *http.Request) (*http.Response, error) {
		switch filepath.Base(req.URL.Path) {
		case "approvals":
			return envelope(204, nil)
		case "poll":
			got := readPayload[leaseRequest](t, req).LeaseID
			if got != lease {
				t.Fatal("changed the lease across restart")
			}
			job = sampleJob(lease)
			return envelope(200, job)
		case "authorize":
			data, err := state.loadJournal(testIdentity)
			if err != nil || data.Active.Phase != authorizePhase {
				t.Fatal("authorization intent was not durable")
			}
			return nil, errors.New("lost affirmative response")
		default:
			t.Fatal("unexpected request")
			return nil, nil
		}
	})
	if err := interrupted.step(context.Background()); err == nil {
		t.Fatal("expected interrupted authorization")
	}
	if _, err := os.Stat(filepath.Join(dir, "marker")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("launched after lost response")
	}

	recovered := worker(t, state, func(req *http.Request) (*http.Response, error) {
		if filepath.Base(req.URL.Path) != "report" {
			t.Fatal("recovered start authorization from a retry")
		}
		body := readPayload[reportBody](t, req)
		if body.Status != "rejected" || body.LeaseID != lease {
			t.Fatal("lost original rejected outcome")
		}
		return envelope(200, terminal(job, body.Result))
	})
	if err := recovered.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !recovered.data.Seen[job.ID] || recovered.data.Active != nil {
		t.Fatal("job veto was not retained")
	}
}

func TestLaunchRecoveryPhases(t *testing.T) {
	for _, phase := range []string{authorizePhase, intentPhase} {
		t.Run(phase, func(t *testing.T) {
			state, _, _ := fixture(t, "printf synthetic")
			job := sampleJob(newLease())
			data := newJournal(testIdentity)
			data.Active = &attempt{Lease: job.LeaseID, Phase: phase, Job: &job}
			if err := state.write("journal.json", data); err != nil {
				t.Fatal(err)
			}
			client := worker(t, state, func(*http.Request) (*http.Response, error) {
				t.Fatal("unexpected network activity while recovering a launch state")
				return nil, nil
			})
			err := client.step(context.Background())
			if phase == intentPhase {
				if !errors.Is(err, ErrUncertain) {
					t.Fatal("missing uncertain launch halt")
				}
				if err := state.Reconcile(job.ID); err != nil {
					t.Fatal(err)
				}
				history, err := state.History()
				if err != nil || len(history) != 1 || history[0].Status != "unknown" {
					t.Fatal("uncertain launch was not recorded")
				}
			} else if err != nil || client.data.Active.Phase != resultPhase || client.data.Active.Result.Status != "rejected" {
				t.Fatal("a prior authorization was treated as fresh")
			}
		})
	}
}

func TestRejectInvalidActionAndPermits(t *testing.T) {
	for _, scenario := range []string{"unknown action", "modified script", "wrong identity", "expired", "unexpected field", "duplicate job"} {
		t.Run(scenario, func(t *testing.T) {
			state, script, dir := fixture(t, "printf launched > marker")
			if scenario != "unknown action" {
				if _, err := state.Approve(testAction, script, "sh", dir, 10); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "modified script" {
				if err := os.WriteFile(script, []byte("printf changed > marker"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var claimed Job
			authorized := false
			client := worker(t, state, func(req *http.Request) (*http.Response, error) {
				switch filepath.Base(req.URL.Path) {
				case "approvals":
					return envelope(204, nil)
				case "poll":
					claimed = sampleJob(readPayload[leaseRequest](t, req).LeaseID)
					if scenario == "unexpected field" {
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"command":"echo synthetic"}`))}, nil
					}
					return envelope(200, claimed)
				case "authorize":
					authorized = true
					permit := authorization(claimed, 15)
					if scenario == "wrong identity" {
						permit.RunnerID = strings.Repeat("0", 32)
					}
					if scenario == "expired" {
						permit = authorization(claimed, 1)
					}
					return envelope(200, permit)
				default:
					t.Fatal("unexpected request")
					return nil, nil
				}
			})
			if scenario == "duplicate job" {
				client.data.Seen[testJobID] = true
			}
			_ = client.step(context.Background())
			if _, err := os.Stat(filepath.Join(dir, "marker")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("unapproved process ran")
			}
			if authorized != (scenario == "wrong identity" || scenario == "expired") {
				t.Fatal("unexpected authorization request")
			}
			if scenario != "unexpected field" && (client.data.Active.Result == nil || client.data.Active.Result.Status != "rejected") {
				t.Fatal("rejection was not persisted")
			}
		})
	}
}

func TestRunningCancellationAndLeaseLoss(t *testing.T) {
	for _, scenario := range []string{"cancel", "revocation", "lease loss", "shutdown"} {
		t.Run(scenario, func(t *testing.T) {
			state, script, dir := fixture(t, "printf ready\nsleep 25")
			if _, err := state.Approve(testAction, script, "sh", dir, 30); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var claimed Job
			client := worker(t, state, func(req *http.Request) (*http.Response, error) {
				switch filepath.Base(req.URL.Path) {
				case "approvals":
					return envelope(204, nil)
				case "poll":
					claimed = sampleJob(readPayload[leaseRequest](t, req).LeaseID)
					return envelope(200, claimed)
				case "authorize":
					window := int64(15)
					if scenario == "lease loss" {
						window = 2
					}
					return envelope(200, authorization(claimed, window))
				case "report":
					body := readPayload[reportBody](t, req)
					if body.Status != "running" {
						return envelope(200, terminal(claimed, body.Result))
					}
					journal, err := state.loadJournal(testIdentity)
					if err != nil || journal.Active.Phase != intentPhase {
						t.Fatal("process lacked durable launch intent")
					}
					switch scenario {
					case "revocation":
						return envelope(401, nil)
					case "lease loss":
						return nil, errors.New("connection lost")
					case "shutdown":
						cancel()
						return nil, context.Canceled
					}
					response := authorization(claimed, 30)
					response.Status, response.CancelRequested, response.StartAuthorized = "running", boolPointer(true), nil
					return envelope(200, response)
				default:
					t.Fatal("unexpected request")
					return nil, nil
				}
			})
			err := client.step(ctx)
			if scenario == "revocation" {
				if !hasStatus(err, 401) {
					t.Fatal("credential rejection was not surfaced")
				}
			} else if err != nil {
				t.Fatal(err)
			}
			history, err := state.History()
			if err != nil || len(history) != 1 || history[0].Status != "cancelled" {
				t.Fatalf("expected durable cancellation: %+v %v", history, err)
			}
		})
	}
}

func TestLocalProtectionAndStaleReports(t *testing.T) {
	state, script, dir := fixture(t, "printf synthetic")
	if _, err := state.Approve(testAction, script, "sh", dir, 10); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"identity.json", "journal.json", "approvals.json"} {
		info, err := os.Stat(filepath.Join(state.dir, file))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("unprotected local state")
		}
	}
	lock, err := state.lock("journal")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if extra, err := state.lock("journal"); err == nil {
		extra.Close()
		t.Fatal("duplicate journal owner")
	}
	if err := os.Chmod(filepath.Join(state.dir, "identity.json"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := state.Status(); err == nil {
		t.Fatal("accepted readable credential file")
	}
	if err := os.Chmod(filepath.Join(state.dir, "identity.json"), 0600); err != nil {
		t.Fatal(err)
	}
	var sizes []int
	client := worker(t, state, func(req *http.Request) (*http.Response, error) {
		body := readPayload[struct {
			Actions []ActionRef `json:"actions"`
		}](t, req)
		sizes = append(sizes, len(body.Actions))
		if len(body.Actions) > 0 {
			return envelope(409, nil)
		}
		return envelope(204, nil)
	})
	if err := client.publishApprovals(context.Background()); err != nil || len(sizes) != 2 || sizes[0] != 1 || sizes[1] != 0 {
		t.Fatalf("unexpected replace-all behavior: %v %v", sizes, err)
	}
	list, err := state.Actions()
	if err != nil || len(list) != 1 || list[0].ActionRef != testAction {
		t.Fatal("stale report modified local approval")
	}
}
