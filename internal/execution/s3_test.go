package execution

import (
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/retry"
)

// restartingS3 is a path-style S3 that answers 503 to each key's first refusals requests, as a store
// restarting beside the workers does, and serves what it holds after.
type restartingS3 struct {
	refusals int
	mu       sync.Mutex
	asked    map[string]int
	objects  map[string][]byte
}

func (f *restartingS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.asked[r.URL.Path]++
	refused := f.asked[r.URL.Path] <= f.refusals
	body, held := f.objects[r.URL.Path]
	f.mu.Unlock()
	switch {
	case refused:
		w.WriteHeader(http.StatusServiceUnavailable)
	case r.Method == http.MethodPut:
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("ETag", `"written"`)
	case r.Method == http.MethodGet && held:
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write(body)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// restarting is an S3Store on a store that refuses each key's first refusals requests, and the backoff
// its client asked for, which the test does not wait out.
func restarting(t *testing.T, refusals int, objects map[string][]byte) (*S3Store, *restartingS3, func() time.Duration) {
	t.Helper()
	fake := &restartingS3{refusals: refusals, asked: map[string]int{}, objects: objects}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	home := t.TempDir()
	for k, v := range map[string]string{
		"ABOM_S3_BUCKET": "abom", "ABOM_S3_ENDPOINT": srv.URL, "ABOM_S3_PATH_STYLE": "true", "ABOM_S3_PREFIX": "",
		"AWS_ACCESS_KEY_ID": "test", "AWS_SECRET_ACCESS_KEY": "test", "AWS_EC2_METADATA_DISABLED": "true",
		"AWS_CONFIG_FILE": filepath.Join(home, "config"), "AWS_SHARED_CREDENTIALS_FILE": filepath.Join(home, "credentials"),
		"AWS_MAX_ATTEMPTS": "", "AWS_RETRY_MODE": "",
	} {
		t.Setenv(k, v)
	}
	var mu sync.Mutex
	var asked time.Duration
	policy := storeBackoff
	storeBackoff = retry.BackoffDelayerFunc(func(attempt int, err error) (time.Duration, error) {
		d, berr := policy.BackoffDelay(attempt, err)
		mu.Lock()
		asked += d
		mu.Unlock()
		return 0, berr
	})
	t.Cleanup(func() { storeBackoff = policy })
	s, err := S3FromEnv(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return s, fake, func() time.Duration { mu.Lock(); defer mu.Unlock(); return asked }
}

// An analysis is a minute or more of a worker's CPU, and the store beside it restarts in seconds: a
// write or a read waits the store out rather than throw the analysis away, as three restarts of the
// kind store threw away eleven.
func TestTheObjectStoreIsWaitedOutThroughARestart(t *testing.T) {
	s, _, _ := restarting(t, 6, map[string][]byte{"/abom/attestation.json": []byte("signed")})

	if err := s.Put(context.Background(), "out/results.json", []byte("edges")); err != nil {
		t.Errorf("a write to a store refusing its first six requests failed: %v", err)
	}
	if body, err := s.Get(context.Background(), "attestation.json", 1<<10); err != nil || string(body) != "signed" {
		t.Errorf("a read of a store refusing its first six requests answered %q, %v", body, err)
	}
}

// A store that does not come back fails the attempt, which is retried later, but only after a minute
// of its absence: no sooner than a restart of it could end.
func TestTheObjectStoreIsGivenUpOnAfterAMinute(t *testing.T) {
	s, fake, waited := restarting(t, 1<<30, nil)

	if err := s.Put(context.Background(), "out/results.json", []byte("edges")); err == nil {
		t.Fatal("a write to a store that never answers succeeded")
	}
	if w := waited(); w < time.Minute {
		t.Errorf("a write gave up after %d requests and %v of a store's absence; want at least a minute",
			fake.asked["/abom/out/results.json"], w)
	}
}

// One coordinator reads the result of every attempt in flight, so one outage is retried by all of
// them at once: no quota on retries cuts that short and fails the attempts past it.
func TestEveryAttemptInFlightWaitsOutTheSameOutage(t *testing.T) {
	const inFlight = 200
	objects := map[string][]byte{}
	for i := range inFlight {
		objects["/abom/attempt-"+strconv.Itoa(i)] = []byte("signed")
	}
	s, _, _ := restarting(t, 5, objects)

	var wg sync.WaitGroup
	failed := make(chan error, inFlight)
	for i := range inFlight {
		wg.Go(func() {
			if _, err := s.Get(context.Background(), "attempt-"+strconv.Itoa(i), 1<<10); err != nil {
				failed <- err
			}
		})
	}
	wg.Wait()
	close(failed)
	if n := len(failed); n > 0 {
		t.Errorf("%d of %d reads failed through one outage, the first: %v", n, inFlight, <-failed)
	}
}

// deletingS3 answers DeleteObjects, recording the keys of each request, and refuses those named in
// refuse as S3 refuses a key it may not delete: in the answer, not as the request's status.
type deletingS3 struct {
	mu       sync.Mutex
	requests [][]string
	refuse   map[string]bool
}

func (f *deletingS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !r.URL.Query().Has("delete") {
		w.WriteHeader(http.StatusNotImplemented)
		return
	}
	var body struct {
		Objects []struct {
			Key string `xml:"Key"`
		} `xml:"Object"`
	}
	if err := xml.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var keys []string
	answer := `<?xml version="1.0" encoding="UTF-8"?><DeleteResult>`
	for _, o := range body.Objects {
		keys = append(keys, o.Key)
		if f.refuse[o.Key] {
			answer += `<Error><Key>` + o.Key + `</Key><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`
		}
	}
	f.mu.Lock()
	f.requests = append(f.requests, keys)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, answer+`</DeleteResult>`)
}

// A landed attempt leaves a few objects and a pass of 100,000 a hundred thousand of them, so they go
// in requests of S3's most, under the store's prefix, and a key S3 would not delete is said, not
// dropped.
func TestDeletingSendsAThousandKeysARequestAndSaysWhatWasRefused(t *testing.T) {
	fake := &deletingS3{refuse: map[string]bool{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	home := t.TempDir()
	for k, v := range map[string]string{
		"ABOM_S3_BUCKET": "abom", "ABOM_S3_ENDPOINT": srv.URL, "ABOM_S3_PATH_STYLE": "true", "ABOM_S3_PREFIX": "tenant",
		"AWS_ACCESS_KEY_ID": "test", "AWS_SECRET_ACCESS_KEY": "test", "AWS_EC2_METADATA_DISABLED": "true",
		"AWS_CONFIG_FILE": filepath.Join(home, "config"), "AWS_SHARED_CREDENTIALS_FILE": filepath.Join(home, "credentials"),
	} {
		t.Setenv(k, v)
	}
	s, err := S3FromEnv(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 1500)
	for i := range keys {
		keys[i] = "attempts/discovery/a/out/" + strconv.Itoa(i)
	}

	if err := s.Delete(context.Background(), keys); err != nil {
		t.Fatal(err)
	}
	if len(fake.requests) != 2 || len(fake.requests[0]) != 1000 || len(fake.requests[1]) != 500 {
		t.Errorf("sent %d requests; want 1,500 keys in two, of 1,000 and 500", len(fake.requests))
	}
	if got := fake.requests[0][0]; got != "tenant/attempts/discovery/a/out/0" {
		t.Errorf("deleted %q, want the key under the store's prefix", got)
	}

	fake.refuse["tenant/attempts/discovery/a/grant.json"] = true
	if err := s.Delete(context.Background(), []string{"attempts/discovery/a/grant.json"}); err == nil ||
		!strings.Contains(err.Error(), "grant.json") {
		t.Errorf("a key S3 refused to delete answered %v", err)
	}
}
