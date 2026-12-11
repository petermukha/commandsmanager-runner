package runner

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func reviewDraft(id string, ref ActionRef, script string) Draft {
	return Draft{id, ref, "pending", &script}
}

func draftClient(t *testing.T, fetch func() []Draft) *api {
	t.Helper()
	client := newAPI("https://fixture.example", testIdentity)
	client.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/v2/runner/drafts" {
			t.Fatal("review called an execution endpoint")
		}
		readPayload[struct{}](t, r)
		return envelope(200, draftBatch{testIdentity.WorkspaceID, testIdentity.RunnerID, fetch()})
	})
	return client
}

func TestReviewDisplaysEscapesAndApprovesSelection(t *testing.T) {
	state, _, cwd := fixture(t, "printf fixture")
	other := ActionRef{strings.Repeat("2", 32), strings.Repeat("3", 64)}
	hostile := "printf 'synthetic\x1b[2J'\n"
	drafts := []Draft{
		reviewDraft(strings.Repeat("0", 32), testAction, hostile),
		reviewDraft(strings.Repeat("1", 32), other, "printf other"),
	}
	client := draftClient(t, func() []Draft { return drafts })
	options := ReviewOptions{Shell: "sh", Directory: cwd, TimeoutSeconds: 30}
	var display bytes.Buffer
	if err := state.review(context.Background(), client, options, strings.NewReader("\n"), &display); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(display.String(), '\x1b') || !strings.Contains(display.String(), `\x1b[2J`) {
		t.Fatal("terminal control characters escaped review rendering")
	}
	if approvals, err := state.approvals(); err != nil || len(approvals) != 0 {
		t.Fatal("default cancellation granted approval")
	}
	if err := state.review(context.Background(), client, options, strings.NewReader("2\n"), &display); err != nil {
		t.Fatal(err)
	}
	list, err := state.Actions()
	if err != nil || len(list) != 1 || list[0].ActionRef != other || list[0].Digest != digest([]byte("printf other")) {
		t.Fatalf("unexpected selection: %+v %v", list, err)
	}
	old := list[0]
	stat, err := os.Stat(old.Script)
	if err != nil || stat.Mode().Perm() != 0400 {
		t.Fatal("approved snapshot was not stored read-only")
	}
	if err := state.review(context.Background(), client, options, strings.NewReader("all\n"), &display); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(old.Script)
	if err != nil || string(content) != "printf other" {
		t.Fatal("batch review modified an existing approved copy")
	}
	list, err = state.Actions()
	if err != nil || len(list) != 2 {
		t.Fatal("batch decision did not approve the displayed set")
	}
}

func TestChangedReviewSnapshotIsRejected(t *testing.T) {
	for _, change := range []string{"assignment", "text", "revision", "removed"} {
		t.Run(change, func(t *testing.T) {
			state, _, cwd := fixture(t, "printf fixture")
			count := 0
			client := draftClient(t, func() []Draft {
				count++
				draft := reviewDraft(strings.Repeat("1", 32), testAction, "printf synthetic")
				if count == 2 {
					switch change {
					case "assignment":
						draft.ID = strings.Repeat("2", 32)
					case "text":
						replacement := "printf changed"
						draft.Script = &replacement
					case "revision":
						draft.Revision = strings.Repeat("2", 64)
					case "removed":
						return []Draft{}
					}
				}
				return []Draft{draft}
			})
			if err := state.review(context.Background(), client, ReviewOptions{"sh", cwd, 30, ""}, strings.NewReader("all\n"), &bytes.Buffer{}); err == nil {
				t.Fatal("approved an obsolete snapshot")
			}
			if approvals, err := state.approvals(); err != nil || len(approvals) != 0 {
				t.Fatal("obsolete approval persisted")
			}
		})
	}
}

func TestYAMLImportRequiresExactReviewedDraft(t *testing.T) {
	script := "printf synthetic"
	state, scriptPath, cwd := fixture(t, script)
	file := filepath.Join(cwd, "plan.yaml")
	plan := "actions:\n  - action: " + testAction.ActionID + "\n    revision: " + testAction.Revision + "\n    script: " + scriptPath +
		"\n    shell: sh\n    directory: " + cwd + "\n    timeout: 5\n"
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, invalid := range []string{plan + "    approve: true\n", strings.Replace(plan, "shell: sh", "shell: !str sh", 1), plan + "    timeout: 5\n"} {
		write(invalid)
		if _, err := parseImport(file); err == nil {
			t.Fatal("accepted unsupported YAML")
		}
	}
	write(plan)
	client := draftClient(t, func() []Draft { return []Draft{reviewDraft(strings.Repeat("4", 32), testAction, script)} })
	if err := state.review(context.Background(), client, ReviewOptions{Import: file}, strings.NewReader("\n"), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if rows, err := state.Actions(); err != nil || len(rows) != 0 {
		t.Fatal("import implicitly approved a draft")
	}
	if err := state.review(context.Background(), client, ReviewOptions{Import: file}, strings.NewReader("all\n"), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	rows, err := state.Actions()
	if err != nil || len(rows) != 1 || rows[0].TimeoutSeconds != 5 || rows[0].Script == scriptPath {
		t.Fatal("did not preserve reviewed import settings and bytes")
	}
}
