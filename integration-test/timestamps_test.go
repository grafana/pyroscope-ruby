package integrationtest

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/pprof/profile"
	pushv1 "github.com/grafana/pyroscope/api/gen/proto/go/push/v1"
	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	"google.golang.org/protobuf/proto"
)

// The last release whose v2 compaction keeps one profile per (series,
// timestamp) and drops the others. 2.5.0 stopped doing that, so with a newer
// image this test could not see the loss; the control in compact guards
// against such an update.
const deduplicatingPyroscopeImage = "grafana/pyroscope:2.4.5@sha256:eddd9a0150428110d06e2dc3bd72aceba0704945326f5d1540dbf8c139706ede"

const (
	workloadA = "timestamps_workload_a"
	workloadB = "timestamps_workload_b"
	cpuType   = "process_cpu:cpu:nanoseconds:cpu:nanoseconds"
	// The SDK upload interval, not configurable.
	interval = 10 * time.Second
	// Level 0 blocks are compacted in batches of this size.
	compactionBatch = 20
)

// Two instances with identical series labels start within the same upload
// interval. An SDK that aligns timestamps to the interval gives their profiles
// equal timestamps, and compaction then drops the profiles of one instance.
func TestProfileTimestamps(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	t.Cleanup(cancel)
	server := startPyroscope(t, ctx)
	const service = "timestamps"
	captureA, captureB := startCapture(t, server), startCapture(t, server)

	// Start both instances early in the same wall-clock interval, 300ms apart.
	const offset = 300 * time.Millisecond
	now := time.Now()
	sleep(t, ctx, now.Truncate(interval).Add(interval+200*time.Millisecond).Sub(now))
	run := func(workload string, capture *capture) *instance {
		return startInstance(t, ctx,
			"PYROSCOPE_TEST_URL="+capture.URL,
			"PYROSCOPE_TEST_SERVICE="+service,
			"WORKLOAD="+workload,
			// Two timer uploads at least, and the final one.
			fmt.Sprintf("RUN_FOR_MS=%d", (interval*5/2).Milliseconds()),
		)
	}
	a := run("a", captureA)
	sleep(t, ctx, offset)
	b := run("b", captureB)
	a.wait(t)
	b.wait(t)

	profilesA, profilesB := captureA.uploads(t), captureB.uploads(t)
	// Keep going after a failed check: with affected SDKs this shows both the
	// equal timestamps and the resulting loss.
	checkTimestamps(t, "a", profilesA, a)
	checkTimestamps(t, "b", profilesB, b)
	if d := b.collecting.Sub(a.collecting); d < offset || b.collecting.Truncate(interval) != a.collecting.Truncate(interval) {
		t.Fatalf("instances started %s apart, want %s within one interval", d, offset)
	}
	seen := make(map[int64]bool)
	for _, p := range profilesA {
		seen[p.TimeNanos] = true
	}
	for _, p := range profilesB {
		if seen[p.TimeNanos] {
			t.Errorf("both instances uploaded a profile with timestamp %s", time.Unix(0, p.TimeNanos).UTC())
		}
	}

	compact(t, ctx, server, service)
	for _, check := range []struct {
		workload string
		profiles []*profile.Profile
	}{{workloadA, profilesA}, {workloadB, profilesB}} {
		var want int64
		for _, p := range check.profiles {
			want += markerValue(p, check.workload, "cpu")
		}
		if want == 0 {
			t.Fatalf("%s uploaded no samples", check.workload)
		}
		got := queryCPU(t, ctx, server, service, check.workload)
		t.Logf("%s: uploaded %s in %d profiles, %s left after compaction",
			check.workload, time.Duration(want), len(check.profiles), time.Duration(got))
		if got != want {
			t.Errorf("%s: compaction dropped %s of %s", check.workload, time.Duration(want-got), time.Duration(want))
		}
	}
}

// checkTimestamps compares the uploaded time ranges with the actual collection.
func checkTimestamps(t *testing.T, name string, profiles []*profile.Profile, i *instance) {
	t.Helper()
	const slack = time.Second
	if len(profiles) < 3 {
		t.Fatalf("instance %s uploaded %d profiles, want at least 3", name, len(profiles))
	}
	start := func(p *profile.Profile) time.Time { return time.Unix(0, p.TimeNanos) }
	end := func(p *profile.Profile) time.Time { return time.Unix(0, p.TimeNanos+p.DurationNanos) }
	first, last := profiles[0], profiles[len(profiles)-1]

	if start(first).Before(i.collecting) || start(first).After(i.collected) {
		t.Errorf("instance %s: first profile starts at %s, but collection started between %s and %s",
			name, start(first).UTC(), i.collecting.UTC(), i.collected.UTC())
	}
	if d := i.exited.Sub(end(last)); d < 0 || d > 5*time.Second {
		t.Errorf("instance %s: last profile ends %s before the process", name, d)
	}
	wholeSeconds := 0
	for n, p := range profiles {
		t.Logf("instance %s: %s + %s", name, start(p).UTC().Format(time.RFC3339Nano), time.Duration(p.DurationNanos))
		if p.TimeNanos%int64(time.Second) == 0 {
			wholeSeconds++
		}
		if d := time.Duration(p.DurationNanos); d > interval+slack {
			t.Errorf("instance %s: profile %d covers %s, interval is %s", name, n, d, interval)
		} else if n > 0 && n < len(profiles)-1 && d < interval-slack {
			t.Errorf("instance %s: profile %d covers %s, interval is %s", name, n, d, interval)
		}
		if n > 0 && p.TimeNanos != profiles[n-1].TimeNanos+profiles[n-1].DurationNanos {
			t.Errorf("instance %s: profile %d does not start where the previous one ends", name, n)
		}
	}
	if wholeSeconds == len(profiles) {
		t.Errorf("instance %s: timestamps are truncated to seconds", name)
	}
}

// compact returns once the blocks written so far are compacted.
func compact(t *testing.T, ctx context.Context, server, service string) {
	t.Helper()
	const first, second = "compaction_control_first", "compaction_control_second"
	// Control: two different profiles of one series with equal timestamps. The
	// server accepts both, and compaction has to drop one of them.
	timestamp := time.Now()
	pushControl(t, ctx, server, service, first, timestamp)
	pushControl(t, ctx, server, service, second, timestamp)
	total := func() int64 {
		return queryCPU(t, ctx, server, service, first) + queryCPU(t, ctx, server, service, second)
	}
	if got := total(); got != 2 {
		t.Fatalf("control before compaction: got %d profiles, want 2", got)
	}
	// Sequential pushes land in separate level 0 blocks of the same shard, and
	// blocks are batched in order. This completes the batch with the control.
	for n := 1; n <= compactionBatch; n++ {
		pushControl(t, ctx, server, service, "compaction_filler", timestamp.Add(time.Duration(n)))
	}
	deadline := time.Now().Add(time.Minute)
	for total() != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("compaction kept both control profiles: %s does not drop duplicates, this test needs a server that does", deduplicatingPyroscopeImage)
		}
		sleep(t, ctx, time.Second)
	}
}

func pushControl(t *testing.T, ctx context.Context, server, service, function string, timestamp time.Time) {
	t.Helper()
	f := &profile.Function{ID: 1, Name: function}
	l := &profile.Location{ID: 1, Line: []profile.Line{{Function: f}}}
	cpu := &profile.ValueType{Type: "cpu", Unit: "nanoseconds"}
	p := &profile.Profile{
		TimeNanos:  timestamp.UnixNano(),
		SampleType: []*profile.ValueType{cpu},
		PeriodType: cpu,
		Period:     1,
		Function:   []*profile.Function{f},
		Location:   []*profile.Location{l},
		Sample:     []*profile.Sample{{Location: []*profile.Location{l}, Value: []int64{1}}},
	}
	var raw bytes.Buffer
	if err := p.Write(&raw); err != nil {
		t.Fatal(err)
	}
	data, err := proto.Marshal(&pushv1.PushRequest{Series: []*pushv1.RawProfileSeries{{
		Labels: []*typesv1.LabelPair{
			{Name: "__name__", Value: "process_cpu"},
			{Name: "service_name", Value: service},
			{Name: "role", Value: "control"},
		},
		Samples: []*pushv1.RawSample{{RawProfile: raw.Bytes()}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server+"/push.v1.PusherService/Push", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/proto")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("push control profile: HTTP %d: %s", resp.StatusCode, body)
	}
}

func queryCPU(t *testing.T, ctx context.Context, server, service, marker string) int64 {
	t.Helper()
	now := time.Now()
	var response querierv1.SelectMergeStacktracesResponse
	err := query(ctx, http.DefaultClient, server, "SelectMergeStacktraces", &querierv1.SelectMergeStacktracesRequest{
		ProfileTypeID: cpuType,
		LabelSelector: fmt.Sprintf(`{service_name=%q}`, service),
		Start:         now.Add(-10 * time.Minute).UnixMilli(),
		End:           now.Add(time.Minute).UnixMilli(),
		Format:        querierv1.ProfileFormat_PROFILE_FORMAT_PPROF,
	}, &response)
	if err != nil {
		t.Fatal(err)
	}
	if response.GetPprof().GetProfile() == nil {
		return 0
	}
	data, err := proto.Marshal(response.GetPprof().GetProfile())
	if err != nil {
		t.Fatal(err)
	}
	p, err := profile.ParseData(data)
	if err != nil {
		t.Fatal(err)
	}
	return markerValue(p, marker, "cpu")
}

// instance is a running fixture process.
type instance struct {
	// Collection started between these two.
	collecting, collected time.Time
	exited                time.Time
	wait                  func(t *testing.T)
}

func startInstance(t *testing.T, ctx context.Context, env ...string) *instance {
	t.Helper()
	command := exec.CommandContext(ctx, "ruby", "timestamps_fixture.rb")
	command.Env = append(os.Environ(), env...)
	command.Stderr = os.Stderr
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	fields := strings.Fields(line)
	if err != nil || len(fields) != 3 || fields[0] != "collecting" {
		t.Fatalf("unexpected fixture output %q: %v", line, err)
	}
	parse := func(s string) time.Time {
		nanos, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return time.Unix(0, nanos)
	}
	i := &instance{collecting: parse(fields[1]), collected: parse(fields[2])}
	i.wait = func(t *testing.T) {
		t.Helper()
		if err := command.Wait(); err != nil {
			t.Fatalf("fixture: %v", err)
		}
		i.exited = time.Now()
	}
	return i
}

// capture forwards uploads to the server and keeps a copy of the profiles.
type capture struct {
	*httptest.Server
	mu       sync.Mutex
	profiles []*profile.Profile
	err      error
}

func startCapture(t *testing.T, server string) *capture {
	t.Helper()
	c := &capture{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := c.forward(w, r, server); err != nil {
			c.mu.Lock()
			c.err = err
			c.mu.Unlock()
			http.Error(w, err.Error(), http.StatusBadGateway)
		}
	}))
	t.Cleanup(c.Close)
	return c
}

func (c *capture) forward(w http.ResponseWriter, r *http.Request, server string) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, server+r.URL.RequestURI(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header = r.Header.Clone()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	reply, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("upload rejected: HTTP %d: %s", resp.StatusCode, reply)
	}
	profiles, err := decodePush(body)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.profiles = append(c.profiles, profiles...)
	c.mu.Unlock()
	_, err = w.Write(reply)
	return err
}

// uploads returns the profiles in time order.
func (c *capture) uploads(t *testing.T) []*profile.Profile {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		t.Fatal(c.err)
	}
	sort.SliceStable(c.profiles, func(i, j int) bool { return c.profiles[i].TimeNanos < c.profiles[j].TimeNanos })
	return c.profiles
}

func decodePush(body []byte) ([]*profile.Profile, error) {
	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	var request pushv1.PushRequest
	if err := proto.Unmarshal(data, &request); err != nil {
		return nil, err
	}
	var profiles []*profile.Profile
	for _, series := range request.Series {
		for _, sample := range series.Samples {
			p, err := profile.ParseData(sample.RawProfile)
			if err != nil {
				return nil, err
			}
			profiles = append(profiles, p)
		}
	}
	return profiles, nil
}

func sleep(t *testing.T, ctx context.Context, d time.Duration) {
	t.Helper()
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-time.After(d):
	}
}

func startPyroscope(t *testing.T, ctx context.Context) string {
	t.Helper()
	container := fmt.Sprintf("pyroscope-ruby-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() {
		if t.Failed() {
			logs, _ := exec.Command("docker", "logs", "--tail", "100", container).CombinedOutput()
			t.Logf("server log:\n%s", logs)
		}
		_ = exec.Command("docker", "rm", "--force", container).Run()
	})
	docker("run", "--detach", "--name", container, "-p", "127.0.0.1::4040", deduplicatingPyroscopeImage,
		"-write-path=segment-writer", "-enable-query-backend-from=1970-01-01T00:00:00Z",
		"-usage-stats.enabled=false", "-self-profiling.disable-push=true",
		"-segment-writer.min-ready-duration=0s", "-metastore.min-ready-duration=0s", "-ingester.min-ready-duration=0s")
	url := "http://" + docker("port", container, "4040/tcp")
	deadline := time.Now().Add(90 * time.Second)
	for {
		resp, err := http.Get(url + "/ready")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return url
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("server is not ready: %v", err)
		}
		sleep(t, ctx, time.Second)
	}
}

func query(ctx context.Context, client *http.Client, url, method string, request, response proto.Message) error {
	data, err := proto.Marshal(request)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		url+"/querier.v1.QuerierService/"+method, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/proto")
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	const limit = 32 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return err
	}
	if len(body) > limit {
		return fmt.Errorf("%s response exceeds %d bytes", method, limit)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d: %.1024s", method, resp.StatusCode, body)
	}
	return proto.Unmarshal(body, response)
}

func markerValue(p *profile.Profile, marker, kind string) int64 {
	index := -1
	for i, typ := range p.SampleType {
		if typ.Type == kind {
			index = i
			break
		}
	}
	if index < 0 {
		return 0
	}
	var value int64
	for _, sample := range p.Sample {
		if sampleHasMarker(sample, marker) {
			value += sample.Value[index]
		}
	}
	return value
}

func sampleHasMarker(sample *profile.Sample, marker string) bool {
	for _, location := range sample.Location {
		for _, line := range location.Line {
			if line.Function != nil && strings.Contains(line.Function.Name, marker) {
				return true
			}
		}
	}
	return false
}
