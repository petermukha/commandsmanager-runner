package runner

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/petermukha/commandsmanager-runner/execution"
)

func TestVerifiedTLSAndRedirectRejection(t *testing.T) {
	var destinationCalls atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { destinationCalls.Add(1) }))
	defer target.Close()
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testIdentity.Credential {
			t.Error("wrong credential")
		}
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	origin, err := normalizeOrigin(source.URL, false)
	if err != nil {
		t.Fatal(err)
	}
	client := newAPI(origin, testIdentity)
	if _, err := client.poll(context.Background(), newLease()); err == nil || hasStatus(err, 307) {
		t.Fatal("default client trusted an untrusted certificate")
	}
	pool := x509.NewCertPool()
	pool.AddCert(source.Certificate())
	pool.AddCert(target.Certificate())
	client.client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: pool}
	if _, err := client.poll(context.Background(), newLease()); !hasStatus(err, 307) {
		t.Fatal("verified TLS or redirect rejection failed", err)
	}
	if destinationCalls.Load() != 0 {
		t.Fatal("contacted redirect destination")
	}
	for _, bad := range []string{"http://127.0.0.1:8081", "https://x.example/path", "https://x.example/?x=1",
		"https://user@x.example", "https://x.example/#fragment"} {
		if _, err := normalizeOrigin(bad, false); err == nil {
			t.Fatal("accepted invalid production origin")
		}
	}
	if _, err := normalizeOrigin("http://127.0.0.1:9999", true); err == nil {
		t.Fatal("accepted arbitrary development origin")
	}
}

func TestJobIdentityAndResultBounds(t *testing.T) {
	job := sampleJob(newLease())
	api := newAPI("https://fixture.example", testIdentity)
	for _, change := range []func(*Job){
		func(job *Job) { job.WorkspaceID = testJobID },
		func(job *Job) { job.RunnerID = testJobID },
		func(job *Job) { job.LeaseID = testJobID },
		func(job *Job) { job.Parameters = []struct{}{{}} },
		func(job *Job) { job.CancelRequested = nil },
	} {
		malformed := job
		change(&malformed)
		if api.validate(malformed, job.LeaseID) == nil {
			t.Fatal("accepted invalid delivery")
		}
	}
	result := wireResult(execution.Result{Status: execution.TimedOut, Duration: time.Hour + time.Second})
	if result.Status != "timed_out" || result.ExitCode != nil || result.DurationMS != nil {
		t.Fatal("invented or clamped result metadata")
	}
}
