package lokipush

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	providerchecksv1 "github.com/mytonprovider/mytonprovider-agent/contracts/gen/go/providerchecks/v1"
)

func provider(pubkey, ip string) *providerchecksv1.ProviderBatch {
	return &providerchecksv1.ProviderBatch{
		ProviderPubkey:  pubkey,
		StorageEndpoint: &providerchecksv1.Endpoint{Ip: ip},
	}
}

func result(pubkey string, rc providerchecksv1.ReasonCode) *providerchecksv1.ContractCheckResult {
	return &providerchecksv1.ContractCheckResult{ProviderPubkey: pubkey, ReasonCode: rc}
}

func capturePush(t *testing.T, results []*providerchecksv1.ContractCheckResult, providers []*providerchecksv1.ProviderBatch) pushRequest {
	t.Helper()
	var got pushRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/loki/api/v1/push" {
			t.Errorf("path = %q, want /loki/api/v1/push", r.URL.Path)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	err := PushRunChecks(context.Background(), srv.URL, srv.Client(), "job-1", "agent-1", "loc-1", 1700000000, 1234, results, providers)
	if err != nil {
		t.Fatalf("PushRunChecks: %v", err)
	}
	return got
}

func decodeLine(t *testing.T, line string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("decode line %q: %v", line, err)
	}
	return m
}

func checkLabels(t *testing.T, s streamEntry, event string) {
	t.Helper()
	want := map[string]string{"job": "runchecks", "event": event, "agent_id": "agent-1"}
	if len(s.Stream) != len(want) {
		t.Fatalf("labels = %v, want %v", s.Stream, want)
	}
	for k, v := range want {
		if s.Stream[k] != v {
			t.Fatalf("labels = %v, want %v", s.Stream, want)
		}
	}
}

func TestPushRunChecksStreamsAndLines(t *testing.T) {
	providers := []*providerchecksv1.ProviderBatch{
		provider("pub-a", "1.1.1.1"),
		provider("pub-b", "2.2.2.2"),
	}
	results := []*providerchecksv1.ContractCheckResult{
		result("pub-a", providerchecksv1.ReasonCode_VALID_STORAGE_PROOF),
		result("pub-a", providerchecksv1.ReasonCode_NOT_FOUND),
		result("pub-b", providerchecksv1.ReasonCode_VALID_STORAGE_PROOF),
		result("pub-b", providerchecksv1.ReasonCode_NOT_FOUND),
		result("pub-x", providerchecksv1.ReasonCode_PING_FAILED),
	}

	got := capturePush(t, results, providers)
	if len(got.Streams) != 2 {
		t.Fatalf("streams = %d, want 2", len(got.Streams))
	}

	job := got.Streams[0]
	checkLabels(t, job, "job")
	if len(job.Values) != 1 {
		t.Fatalf("job values = %d, want 1", len(job.Values))
	}
	jl := decodeLine(t, job.Values[0][1])
	if jl["job_id"] != "job-1" {
		t.Fatalf("job line job_id = %v, want job-1", jl["job_id"])
	}
	if _, ok := jl["storage_ip"]; ok {
		t.Fatalf("job line has storage_ip: %v", jl)
	}
	if jl["total"] != 5.0 || jl["valid"] != 2.0 || jl["invalid"] != 3.0 {
		t.Fatalf("job line total/valid/invalid = %v/%v/%v, want 5/2/3", jl["total"], jl["valid"], jl["invalid"])
	}

	ip := got.Streams[1]
	checkLabels(t, ip, "ip")
	if len(ip.Values) != 3 {
		t.Fatalf("ip values = %d, want 3", len(ip.Values))
	}
	type counts struct{ total, valid, invalid float64 }
	want := map[string]counts{
		"1.1.1.1": {2, 1, 1},
		"2.2.2.2": {2, 1, 1},
		"unknown": {1, 0, 1},
	}
	lines := make(map[string]string)
	for _, v := range ip.Values {
		if v[0] != job.Values[0][0] {
			t.Fatalf("ip ts = %s, want %s", v[0], job.Values[0][0])
		}
		l := decodeLine(t, v[1])
		if l["job_id"] != "job-1" {
			t.Fatalf("ip line job_id = %v, want job-1", l["job_id"])
		}
		addr, _ := l["storage_ip"].(string)
		w, ok := want[addr]
		if !ok {
			t.Fatalf("ip line storage_ip = %v, want one of %v", l["storage_ip"], want)
		}
		if _, dup := lines[addr]; dup {
			t.Fatalf("storage_ip %s appears twice", addr)
		}
		lines[addr] = v[1]
		if l["total"] != w.total || l["valid"] != w.valid || l["invalid"] != w.invalid {
			t.Fatalf("%s total/valid/invalid = %v/%v/%v, want %v", addr, l["total"], l["valid"], l["invalid"], w)
		}
	}
	// Same ts and same counts: only storage_ip keeps Loki from dropping one line as a duplicate.
	a := decodeLine(t, lines["1.1.1.1"])
	b := decodeLine(t, lines["2.2.2.2"])
	delete(a, "storage_ip")
	delete(b, "storage_ip")
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("lines for equal counts differ beyond storage_ip:\n%s\n%s", lines["1.1.1.1"], lines["2.2.2.2"])
	}
}

func TestPushRunChecksNoResultsSendsJobStreamOnly(t *testing.T) {
	got := capturePush(t, nil, []*providerchecksv1.ProviderBatch{provider("pub-a", "1.1.1.1")})
	if len(got.Streams) != 1 {
		t.Fatalf("streams = %d, want 1", len(got.Streams))
	}
	checkLabels(t, got.Streams[0], "job")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPushRunChecksEmptyBaseURL(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})}

	err := PushRunChecks(context.Background(), "", client, "job-1", "agent-1", "loc-1", 0, 0,
		[]*providerchecksv1.ContractCheckResult{result("pub-a", providerchecksv1.ReasonCode_VALID_STORAGE_PROOF)}, nil)
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if calls != 0 {
		t.Fatalf("requests = %d, want 0", calls)
	}
}

func TestPushRunChecksNon2xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	err := PushRunChecks(context.Background(), srv.URL, srv.Client(), "job-1", "agent-1", "loc-1", 0, 0, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("err = %v, want status 500", err)
	}
}
