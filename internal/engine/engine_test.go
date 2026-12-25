package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quinnovator/inhouse/internal/authz"
	"github.com/quinnovator/inhouse/internal/spec"
	"github.com/quinnovator/inhouse/internal/store"
	"github.com/quinnovator/inhouse/internal/vault"
)

type fakeRuntime struct {
	mu        sync.Mutex
	running   map[string]bool
	starts    map[string]int
	stops     map[string]int
	unhealthy map[int]bool // revisions whose checks fail
	stuck     map[int]bool // revisions that don't stop
	partial   bool         // Running reports false: some container is down
	logs      string
	upHook    func(store.Revision)
	env       map[string]map[string]string // platform env each revision was last brought up with
	strays    []store.Revision             // labelled pods with no revision row
	orphans   []string                     // pods RemoveOrphan removed
	swept     []string                     // services whose secrets were swept
}

func key(r store.Revision) string { return fmt.Sprintf("%s/%d", r.Service, r.Rev) }

func (f *fakeRuntime) Resolve(ctx context.Context, image string) (string, error) {
	if strings.Contains(image, "slow") {
		<-ctx.Done()
		return "", errors.New("podman API unavailable")
	}
	if strings.Contains(image, "large") {
		select {
		case <-ctx.Done():
			return "", errors.New("podman API unavailable")
		case <-time.After(60 * time.Millisecond):
		}
	}
	if strings.Contains(image, "missing") {
		return "", errors.New("image pull failed: manifest unknown")
	}
	if spec.Pinned(image) {
		return image, nil
	}
	// Tags of the same length resolve to the same digest, standing in for
	// two tags of one image.
	tag := image[strings.LastIndex(image, ":")+1:]
	return image[:strings.LastIndex(image, ":")] + "@sha256:" + strings.Repeat(string("abcdef"[len(tag)%6]), 64), nil
}
func (f *fakeRuntime) Up(_ context.Context, r store.Revision, env map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.upHook != nil {
		f.upHook(r)
	}
	if f.env == nil {
		f.env = map[string]map[string]string{}
	}
	f.env[key(r)] = env
	f.running[key(r)] = true
	f.starts[key(r)]++
	return nil
}
func (f *fakeRuntime) Running(_ context.Context, r store.Revision) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running[key(r)] && !f.partial, nil
}
func (f *fakeRuntime) Check(_ context.Context, r store.Revision, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unhealthy[r.Rev] {
		return errors.New("HTTP 500 from /health")
	}
	if !f.running[key(r)] {
		return errors.New("container is not running")
	}
	return nil
}
func (f *fakeRuntime) Stop(_ context.Context, r store.Revision) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops[key(r)]++
	if f.stuck[r.Rev] && f.running[key(r)] {
		return errors.New("containers still running")
	}
	f.running[key(r)] = false
	return nil
}
func (f *fakeRuntime) Remove(_ context.Context, r store.Revision) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.running, key(r))
	return nil
}
func (f *fakeRuntime) Logs(context.Context, store.Revision, string, int) (string, error) {
	return f.logs, nil
}
func (f *fakeRuntime) Pods(context.Context) ([]store.Revision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]store.Revision(nil), f.strays...), nil
}
func (f *fakeRuntime) RemoveOrphan(_ context.Context, r store.Revision) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.orphans = append(f.orphans, key(r))
	return nil
}
func (f *fakeRuntime) RemoveServiceSecrets(_ context.Context, service string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.swept = append(f.swept, service)
	return nil
}

type fakeVolumes struct {
	snapshots map[string]bool
	restored  []string
	deleted   []string
	onRestore func(store.Revision)
}

func (v *fakeVolumes) Snapshot(_ context.Context, r store.Revision) error {
	if len(r.Spec.VolumeNames()) > 0 {
		v.snapshots[key(r)] = true
	}
	return nil
}
func (v *fakeVolumes) CheckRestore(_ context.Context, r store.Revision) error {
	if !v.snapshots[key(r)] {
		return errors.New("no snapshot")
	}
	return nil
}
func (v *fakeVolumes) Restore(_ context.Context, r store.Revision, from int) error {
	if v.onRestore != nil {
		v.onRestore(r)
	}
	v.restored = append(v.restored, fmt.Sprintf("%s<-r%d", key(r), from))
	return nil
}
func (v *fakeVolumes) Delete(_ context.Context, s store.Service) error {
	v.deleted = append(v.deleted, s.Name)
	return nil
}

type fakeEdges struct {
	mu        sync.Mutex
	ports     map[string]int
	nodes     map[string]bool
	stopped   map[string]error // listeners that stopped serving
	ensures   map[string]int
	ensureErr error // Ensure fails, and a stopped listener stays stopped
	failNext  bool
	deletions []string
	switched  map[string]store.Revision // the revision each edge last switched to
	retired   []string                  // service/port of each Retire
}

func (f *fakeEdges) Ensure(_ context.Context, name string, _ store.Kind, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensures[name]++
	if f.ensureErr != nil {
		if f.stopped[name] != nil {
			f.stopped[name] = f.ensureErr
		}
		return "", f.ensureErr
	}
	f.nodes[name] = true
	delete(f.stopped, name)
	return name + ".example.ts.net", nil
}
func (f *fakeEdges) Stopped(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopped[name]
}
func (f *fakeEdges) Switch(r store.Revision) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext {
		f.failNext = false
		return errors.New("injected crash after cutover")
	}
	f.ports[r.Service] = r.Port
	if f.switched == nil {
		f.switched = map[string]store.Revision{}
	}
	f.switched[r.Service] = r
	return nil
}
func (f *fakeEdges) Retire(name string, port int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retired = append(f.retired, fmt.Sprintf("%s/%d", name, port))
}
func (f *fakeEdges) Addrs(name string) (string, string) { return "100.64.0.7", "fd7a:115c:a1e0::7" }
func (f *fakeEdges) Port(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ports[name]
}
func (f *fakeEdges) Clear(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.ports, name)
}
func (f *fakeEdges) Delete(_ context.Context, name string, _ store.Kind) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.nodes, name)
	delete(f.ports, name)
	f.deletions = append(f.deletions, name)
	return nil
}

type harness struct {
	*Engine
	rt    *fakeRuntime
	vols  *fakeVolumes
	edges *fakeEdges
	db    *store.Store
}

func setup(t *testing.T) *harness {
	t.Helper()
	return setupIn(t, t.TempDir())
}

// setupIn runs the engine on the database and age key in dir.
func setupIn(t *testing.T, dir string) *harness {
	t.Helper()
	db, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	v, err := vault.Open(db, filepath.Join(dir, "age.key"))
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{
		rt:    &fakeRuntime{running: map[string]bool{}, starts: map[string]int{}, stops: map[string]int{}, unhealthy: map[int]bool{}},
		vols:  &fakeVolumes{snapshots: map[string]bool{}},
		edges: &fakeEdges{ports: map[string]int{}, nodes: map[string]bool{}, stopped: map[string]error{}, ensures: map[string]int{}},
		db:    db,
	}
	cfg := DefaultConfig()
	cfg.Drain, cfg.HealthInterval = time.Millisecond, time.Millisecond
	h.Engine = New(cfg, db, v, h.rt, h.vols, h.edges)
	return h
}

func admin() context.Context {
	return authz.With(context.Background(), authz.Principal{ID: "owner@example.com", Grants: []authz.Grant{{Role: authz.Admin}}})
}

func agent(id string) context.Context {
	return authz.With(context.Background(), authz.Principal{ID: id, Grants: []authz.Grant{{Role: authz.Deployer, Services: []string{"preview-*"}, Expose: []string{"tailnet"}, MaxTTL: "24h"}}})
}

func stack(name, image, extra string) []byte {
	return []byte("name: " + name + "\n" + extra + "containers:\n  web:\n    image: " + image + "\n    port: 80\n    health: {path: /health, timeout: 5s}\n")
}

func withVolume(raw []byte) []byte {
	return []byte(strings.Replace(string(raw), "port: 80\n", "port: 80\n    volumes: {data: /data}\n", 1))
}

// run records a request and reconciles until it settles.
func (h *harness) run(t *testing.T, o store.Operation, err error) store.Operation {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if err = h.reconcile(context.Background(), o.Service); err != nil {
		t.Fatal(err)
	}
	o, err = h.db.Operation(context.Background(), o.ID)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func (h *harness) deploy(t *testing.T, raw []byte, key string) store.Operation {
	t.Helper()
	o, err := h.Deploy(admin(), raw, key)
	return h.run(t, o, err)
}

func (h *harness) service(t *testing.T, name string) store.Service {
	t.Helper()
	s, err := h.db.Service(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestDeployCutsOverAfterHealth(t *testing.T) {
	h := setup(t)
	o := h.deploy(t, stack("hello", "docker.io/traefik/whoami:1", ""), "k1")
	if o.State != store.Succeeded || o.Rev != 1 {
		t.Fatalf("%+v", o)
	}
	s := h.service(t, "hello")
	r, _ := h.db.Revision(context.Background(), "hello", 1)
	if s.Current != 1 || s.DNS != "hello.example.ts.net" || h.edges.ports["hello"] != r.Port || r.State != store.Live {
		t.Fatalf("%+v %+v", s, r)
	}
	if !spec.Pinned(r.Spec.Containers["web"].Image) {
		t.Fatal("image not pinned to a digest")
	}
}

func TestFailedHealthKeepsLiveAndRollbackIsNewRevision(t *testing.T) {
	h := setup(t)
	h.rt.logs = "boom: listening failed\n"
	h.deploy(t, stack("hello", "docker.io/traefik/whoami:1", ""), "one")
	port := h.edges.ports["hello"]
	h.rt.unhealthy[2] = true
	failed := h.deploy(t, stack("hello", "docker.io/traefik/whoami:two", ""), "two")
	if failed.State != store.OpFailed || !strings.Contains(failed.Reason, "health") {
		t.Fatalf("%+v", failed)
	}
	if s := h.service(t, "hello"); s.Current != 1 || h.edges.ports["hello"] != port {
		t.Fatal("a failed candidate moved traffic")
	}
	if h.rt.running["hello/2"] {
		t.Fatal("failed candidate still running")
	}
	events, _ := h.db.Events(context.Background(), store.EventQuery{Service: "hello", Limit: 100})
	found := false
	for _, ev := range events {
		found = found || (ev.Kind == "failure_logs" && strings.Contains(ev.Message, "boom"))
	}
	if !found {
		t.Fatal("failure logs not recorded")
	}
	o, err := h.Rollback(admin(), "hello", 1, false, "rb")
	o = h.run(t, o, err)
	if o.State != store.Succeeded || o.Rev != 3 || h.service(t, "hello").Current != 3 {
		t.Fatalf("%+v", o)
	}
	r1, _ := h.db.Revision(context.Background(), "hello", 1)
	r3, _ := h.db.Revision(context.Background(), "hello", 3)
	if r1.Hash != r3.Hash {
		t.Fatal("rollback did not copy the exact revision")
	}
	again, err := h.Rollback(admin(), "hello", 1, false, "rb")
	if err != nil || again.ID != o.ID {
		t.Fatal("rollback retry with the same key was not idempotent")
	}
}

func TestIdempotencyAndNoop(t *testing.T) {
	h := setup(t)
	first := h.deploy(t, stack("hello", "docker.io/traefik/whoami:1", ""), "same")
	retry, err := h.Deploy(admin(), stack("hello", "docker.io/traefik/whoami:1", ""), "same")
	if err != nil || retry.ID != first.ID {
		t.Fatal("retry created a new operation")
	}
	if _, err = h.Deploy(admin(), stack("hello", "docker.io/traefik/whoami:2", ""), "same"); err == nil {
		t.Fatal("reused key accepted for a different request")
	}
	// A different tag resolving to the same digest is a no-op on the live revision.
	noop := h.deploy(t, stack("hello", "docker.io/traefik/whoami:7", ""), "other")
	if noop.State != store.Succeeded || noop.Rev != first.Rev {
		t.Fatalf("%+v", noop)
	}
	// So is adding version: 1 to a spec deployed without one.
	versioned := h.deploy(t, append([]byte("version: 1\n"), stack("hello", "docker.io/traefik/whoami:1", "")...), "versioned")
	if versioned.State != store.Succeeded || versioned.Rev != first.Rev {
		t.Fatalf("%+v", versioned)
	}
	revs, _ := h.db.Revisions(context.Background(), "hello")
	if len(revs) != 1 {
		t.Fatalf("no-op left %d revisions", len(revs))
	}
}

func TestPlanWarnsAboutAMissingVersion(t *testing.T) {
	h := setup(t)
	warned := func(raw []byte) bool {
		p, err := h.Plan(admin(), raw)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(strings.Join(p.Warnings, " "), "no version")
	}
	if !warned(stack("hello", "docker.io/traefik/whoami:1", "")) {
		t.Fatal("no warning for a spec without a version")
	}
	if warned(stack("hello", "docker.io/traefik/whoami:1", "version: 1\n")) {
		t.Fatal("warned about a versioned spec")
	}
}

func TestPullFailureLeavesLiveRevision(t *testing.T) {
	h := setup(t)
	h.deploy(t, stack("hello", "docker.io/traefik/whoami:1", ""), "")
	o := h.deploy(t, stack("hello", "docker.io/library/missing:1", ""), "")
	if o.State != store.OpFailed || !strings.Contains(o.Reason, "pull failed") || h.service(t, "hello").Current != 1 {
		t.Fatalf("%+v", o)
	}
}

func TestPullTimeoutAppliesPerImageAndSaysSo(t *testing.T) {
	h := setup(t)
	h.cfg.PullTimeout = 20 * time.Millisecond
	h.deploy(t, stack("hello", "docker.io/traefik/whoami:1", ""), "")
	o := h.deploy(t, stack("hello", "docker.io/library/slow:1", ""), "")
	if o.State != store.OpFailed || !strings.Contains(o.Reason, "raise -pull-timeout") || h.service(t, "hello").Current != 1 {
		t.Fatalf("%+v", o)
	}
	// Each of two large images fits the timeout, though both together don't.
	h.cfg.PullTimeout = 100 * time.Millisecond
	two := "name: hello\ncontainers:\n  web:\n    image: docker.io/library/large:1\n    port: 80\n    health: {path: /health, timeout: 5s}\n  side: {image: docker.io/library/large-side:1}\n"
	if o = h.deploy(t, []byte(two), ""); o.State != store.Succeeded {
		t.Fatalf("%+v", o)
	}
}

func TestResumesAfterCrashAndRestartsAfterReboot(t *testing.T) {
	h := setup(t)
	o, err := h.Deploy(admin(), stack("hello", "docker.io/traefik/whoami:1", ""), "")
	if err != nil {
		t.Fatal(err)
	}
	h.edges.failNext = true
	if err = h.reconcile(context.Background(), "hello"); err == nil {
		t.Fatal("expected the injected crash")
	}
	saved, _ := h.db.Operation(context.Background(), o.ID)
	if saved.State != store.Running || h.service(t, "hello").Current != 1 {
		t.Fatal("cutover was not durable before the crash")
	}
	if o = h.run(t, o, nil); o.State != store.Succeeded || h.edges.ports["hello"] == 0 {
		t.Fatal("did not resume after the crash")
	}
	// Reboot: pods and edges are gone, the database remains.
	h.rt.running["hello/1"] = false
	h.edges.Clear("hello")
	if err = h.reconcile(context.Background(), "hello"); err != nil {
		t.Fatal(err)
	}
	if h.rt.starts["hello/1"] != 2 || h.edges.ports["hello"] == 0 {
		t.Fatal("live revision not restored")
	}
	// Steady state does nothing.
	if err = h.reconcile(context.Background(), "hello"); err != nil || h.rt.starts["hello/1"] != 2 {
		t.Fatal("steady state restarted the pod")
	}
	// Daemon restart: the pod kept running, only the edge is gone. It gets
	// traffic back after passing health, without a restart.
	h.edges.Clear("hello")
	if err = h.reconcile(context.Background(), "hello"); err != nil || h.rt.starts["hello/1"] != 2 || h.edges.ports["hello"] == 0 {
		t.Fatal("a running live revision was restarted or not served")
	}
	if s := h.service(t, "hello"); s.Health != store.Healthy || s.Restarts != 1 {
		t.Fatalf("%+v", s)
	}
}

func (h *harness) kinds(t *testing.T, service string) string {
	t.Helper()
	events, err := h.db.Events(context.Background(), store.EventQuery{Service: service, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, ev := range events {
		out = append(out, ev.Kind)
	}
	return strings.Join(out, " ")
}

func TestHungLiveRevisionIsRestartedWithBackoff(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.deploy(t, stack("hello", "docker.io/traefik/whoami:1", ""), "")
	port := h.edges.ports["hello"]
	probe := func() {
		t.Helper()
		if _, err := h.probe(ctx, "hello"); err != nil {
			t.Fatal(err)
		}
	}
	// It keeps running but stops answering.
	h.rt.unhealthy[1] = true
	probe()
	probe()
	if s := h.service(t, "hello"); s.Health != store.Healthy || h.rt.starts["hello/1"] != 1 || h.edges.ports["hello"] != port {
		t.Fatal("restarted before ProbeFailures probes failed in a row")
	}
	probe()
	s := h.service(t, "hello")
	if h.rt.stops["hello/1"] != 1 || h.rt.starts["hello/1"] != 2 || h.edges.ports["hello"] != 0 {
		t.Fatal("hung revision was not restarted and taken out of service")
	}
	if s.Health != store.Degraded || s.Restarts != 1 || !strings.HasPrefix(s.HealthReason, "restart failed: health check timed out") {
		t.Fatalf("%+v", s)
	}
	detail, err := h.Get(admin(), "hello")
	if err != nil || detail.Service.Health != store.Degraded {
		t.Fatal("get_service does not show the service as degraded", err)
	}

	// Still within the backoff: nothing happens, however often it is probed.
	h.rt.unhealthy[1] = false
	h.cfg.RestartBackoff = time.Hour
	probe()
	if err = h.reconcile(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	if h.rt.starts["hello/1"] != 2 || h.edges.ports["hello"] != 0 {
		t.Fatal("restarted again within the backoff")
	}

	h.cfg.RestartBackoff = time.Millisecond
	probe()
	if s = h.service(t, "hello"); s.Health != store.Healthy || s.HealthReason != "" || s.Restarts != 2 || h.rt.starts["hello/1"] != 3 || h.edges.ports["hello"] != port {
		t.Fatalf("did not recover: %+v", s)
	}
	if got := h.kinds(t, "hello"); !strings.HasSuffix(got, "cutover succeeded degraded restarting degraded restarting recovered") {
		t.Fatal(got)
	}

	// Healthy for RestartReset: the next restart counts as the first again.
	probe()
	if h.service(t, "hello").Restarts != 2 {
		t.Fatal("restarts cleared too early")
	}
	h.cfg.RestartReset = 0
	probe()
	if s = h.service(t, "hello"); s.Restarts != 0 || s.Health != store.Healthy {
		t.Fatalf("%+v", s)
	}
}

func TestRestartBackoffDoublesUpToTheMaximum(t *testing.T) {
	h := setup(t)
	got := []string{}
	for n := 1; n <= 7; n++ {
		got = append(got, h.backoff(n).String())
	}
	if fmt.Sprint(got) != "[10s 20s 40s 1m20s 2m40s 5m0s 5m0s]" {
		t.Fatal(got)
	}
}

func TestProbesRunBetweenPasses(t *testing.T) {
	h := setup(t)
	h.deploy(t, stack("hello", "docker.io/traefik/whoami:1", ""), "")
	h.cfg.Interval, h.cfg.ProbeInterval = time.Hour, 5*time.Millisecond
	h.rt.unhealthy[1] = true
	// The hang clears once the pod is restarted.
	h.rt.upHook = func(r store.Revision) { delete(h.rt.unhealthy, r.Rev) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- h.Run(ctx) }()
	defer func() { cancel(); <-done }()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if s := h.service(t, "hello"); s.Restarts == 1 && s.Health == store.Healthy {
			return
		}
	}
	t.Fatalf("hung revision was not restarted by probes: %+v", h.service(t, "hello"))
}

func TestStoppedListenerIsRestartedWithBackoff(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.deploy(t, stack("hello", "docker.io/traefik/whoami:1", ""), "")
	port := h.edges.ports["hello"]
	ensures := h.edges.ensures["hello"]
	stop := func() {
		h.edges.mu.Lock()
		h.edges.stopped["hello"] = errors.New("tsnet: use of closed network connection")
		h.edges.mu.Unlock()
	}

	// A pass brings it back without touching the healthy revision.
	stop()
	if err := h.reconcile(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	s := h.service(t, "hello")
	if h.edges.Stopped("hello") != nil || h.edges.ensures["hello"] != ensures+1 || h.edges.ports["hello"] != port {
		t.Fatal("listener was not restarted")
	}
	if s.Health != store.Healthy || s.Restarts != 0 || h.rt.starts["hello/1"] != 1 || h.rt.stops["hello/1"] != 0 {
		t.Fatalf("a stopped listener restarted the revision: %+v", s)
	}
	if got := h.kinds(t, "hello"); !strings.HasSuffix(got, "cutover succeeded listener_stopped listener_restarted") {
		t.Fatal(got)
	}

	// It stops again at once, and its node can't come back: within the
	// backoff a probe only reports it, however often it runs.
	stop()
	h.edges.ensureErr = errors.New("node hello did not come online")
	for range 3 {
		if _, err := h.probe(ctx, "hello"); err == nil || !strings.Contains(err.Error(), "use of closed network connection") {
			t.Fatal(err)
		}
	}
	if h.edges.ensures["hello"] != ensures+1 {
		t.Fatal("restarted within the backoff")
	}
	h.cfg.RestartBackoff = time.Millisecond
	time.Sleep(5 * time.Millisecond)
	if _, err := h.probe(ctx, "hello"); err == nil || !strings.Contains(err.Error(), "did not come online") {
		t.Fatal(err)
	}
	if h.edges.ensures["hello"] != ensures+2 || h.edges.Stopped("hello") == nil {
		t.Fatal("a failed restart was not retried, or not left stopped")
	}

	// The node comes back: the next restart after the backoff recovers.
	h.edges.ensureErr = nil
	time.Sleep(5 * time.Millisecond)
	if _, err := h.probe(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	if h.edges.Stopped("hello") != nil || h.edges.ports["hello"] != port || h.service(t, "hello").Health != store.Healthy {
		t.Fatal("listener did not recover")
	}
	if got := h.kinds(t, "hello"); !strings.HasSuffix(got, "listener_restarted listener_stopped listener_stopped listener_restarted") {
		t.Fatal(got)
	}
	if n := h.relistens["hello"].n; n != 3 {
		t.Fatalf("%d restarts in a row", n)
	}
}

func TestRevisionIsProbedWhileListenerIsDown(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.deploy(t, stack("hello", "docker.io/traefik/whoami:1", ""), "")
	port := h.edges.ports["hello"]
	h.edges.stopped["hello"] = errors.New("tsnet: use of closed network connection")
	h.edges.ensureErr = errors.New("node hello did not come online")
	// The app hangs while its listener can't come back; a restart clears it.
	h.rt.unhealthy[1] = true
	h.rt.upHook = func(r store.Revision) { delete(h.rt.unhealthy, r.Rev) }
	for range h.cfg.ProbeFailures - 1 {
		if _, err := h.probe(ctx, "hello"); err == nil {
			t.Fatal("a stopped listener was not reported")
		}
	}
	if h.rt.stops["hello/1"] != 0 {
		t.Fatal("restarted before ProbeFailures probes failed in a row")
	}
	h.edges.ensureErr = nil
	if _, err := h.probe(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	s := h.service(t, "hello")
	if s.Restarts != 1 || s.Health != store.Healthy || h.rt.starts["hello/1"] != 2 {
		t.Fatalf("hung app was not restarted while its listener was down: %+v", s)
	}
	if h.edges.Stopped("hello") != nil || h.edges.ports["hello"] != port {
		t.Fatal("listener did not come back with the restarted revision")
	}
}

func TestRecreateStopsWriterAndRestartsItOnFailure(t *testing.T) {
	h := setup(t)
	first := h.deploy(t, withVolume(stack("db", "docker.io/library/postgres:17", "")), "")
	r1, _ := h.db.Revision(context.Background(), "db", first.Rev)
	if r1.Spec.UpdateStrategy != spec.Recreate {
		t.Fatal("volumes did not imply recreate")
	}
	h.rt.upHook = func(r store.Revision) {
		if r.Rev == 2 && h.rt.running["db/1"] {
			t.Error("candidate started while the old writer was running")
		}
	}
	h.rt.unhealthy[2] = true
	o := h.deploy(t, withVolume(stack("db", "docker.io/library/postgres:18.1", "")), "")
	if o.State != store.OpFailed {
		t.Fatalf("%+v", o)
	}
	if !h.rt.running["db/1"] || h.rt.stops["db/1"] == 0 || h.edges.ports["db"] != r1.Port {
		t.Fatal("old revision was not stopped and then restored")
	}
	if s := h.service(t, "db"); s.Health != store.Healthy || s.Restarts != 0 {
		t.Fatalf("restoring a deliberately stopped writer counted as a failure: %+v", s)
	}
	if !h.vols.snapshots["db/2"] {
		t.Fatal("no pre-deploy snapshot")
	}
}

func TestVolumeRestoreIsAdminOnlyAndStopsWriterFirst(t *testing.T) {
	h := setup(t)
	h.deploy(t, withVolume(stack("blog", "docker.io/library/app:1", "")), "")
	h.deploy(t, withVolume(stack("blog", "docker.io/library/app:22", "")), "")
	deployer := authz.With(context.Background(), authz.Principal{ID: "ci", Grants: []authz.Grant{{Role: authz.Deployer, Services: []string{"blog"}, Expose: []string{"tailnet"}}}})
	if _, err := h.Rollback(deployer, "blog", 1, true, ""); !errors.Is(err, authz.ErrForbidden) {
		t.Fatal(err)
	}
	h.vols.onRestore = func(store.Revision) {
		if h.rt.running["blog/2"] {
			t.Error("restored volumes while the writer was running")
		}
	}
	o, err := h.Rollback(admin(), "blog", 1, true, "")
	if o = h.run(t, o, err); o.State != store.Succeeded || len(h.vols.restored) != 1 || h.vols.restored[0] != "blog/3<-r1" {
		t.Fatalf("%+v %v", o, h.vols.restored)
	}
}

func TestDeleteAndExpiry(t *testing.T) {
	h := setup(t)
	h.deploy(t, stack("hello", "docker.io/traefik/whoami:1", ""), "")
	o, err := h.Delete(admin(), "hello", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.Deploy(admin(), stack("hello", "docker.io/traefik/whoami:2", ""), ""); err == nil {
		t.Fatal("deploy accepted while deleting")
	}
	h.rt.strays = []store.Revision{{Service: "hello", Rev: 7}, {Service: "other", Rev: 1}}
	if o = h.run(t, o, nil); o.State != store.Succeeded || len(h.rt.running) != 0 || len(h.edges.deletions) != 1 {
		t.Fatalf("%+v %v", o, h.rt.running)
	}
	if fmt.Sprint(h.rt.orphans) != "[hello/7]" || fmt.Sprint(h.rt.swept) != "[hello]" {
		t.Fatal("teardown left or overreached on stray pods or secrets:", h.rt.orphans, h.rt.swept)
	}
	h.rt.strays = nil
	if _, err = h.db.Service(context.Background(), "hello"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("service row survived delete")
	}

	// An agent may deploy and delete only its own short-lived previews.
	if _, err = h.Deploy(agent("node:a"), stack("preview-x", "docker.io/traefik/whoami:1", "ttl: 48h\n"), ""); !errors.Is(err, authz.ErrForbidden) {
		t.Fatal("ttl above max_ttl accepted")
	}
	if _, err = h.Deploy(agent("node:a"), stack("blog", "docker.io/traefik/whoami:1", "ttl: 1h\n"), ""); !errors.Is(err, authz.ErrForbidden) {
		t.Fatal("service outside grant accepted")
	}
	o, err = h.Deploy(agent("node:a"), stack("preview-x", "docker.io/traefik/whoami:1", "ttl: 1s\n"), "")
	h.run(t, o, err)
	if _, err = h.Delete(agent("node:b"), "preview-x", ""); !errors.Is(err, authz.ErrForbidden) {
		t.Fatal("another agent deleted the preview")
	}
	time.Sleep(1100 * time.Millisecond)
	if err = h.reconcile(context.Background(), "preview-x"); err != nil {
		t.Fatal(err)
	}
	if _, err = h.db.Service(context.Background(), "preview-x"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("expired preview survived")
	}
}

func TestImmutableKindExposureAndReservedName(t *testing.T) {
	h := setup(t)
	h.deploy(t, stack("hello", "docker.io/traefik/whoami:1", ""), "")
	for _, raw := range [][]byte{
		stack("hello", "docker.io/traefik/whoami:1", "ttl: 1h\n"),
		stack("hello", "docker.io/traefik/whoami:1", "expose: funnel\n"),
		stack("deploy", "docker.io/traefik/whoami:1", ""),
	} {
		if _, err := h.Deploy(admin(), raw, ""); !IsInvalid(err) {
			t.Fatalf("accepted %s: %v", raw, err)
		}
	}
}

func TestBusyServiceNamesRunningOperation(t *testing.T) {
	h := setup(t)
	o, err := h.Deploy(admin(), stack("hello", "docker.io/traefik/whoami:1", ""), "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.Deploy(admin(), stack("hello", "docker.io/traefik/whoami:2", ""), "")
	var conflict *store.Conflict
	if !errors.As(err, &conflict) || conflict.OperationID != o.ID {
		t.Fatal(err)
	}
	if o.Rev != 0 {
		t.Fatal("pending deploy exposed its reserved revision")
	}
}

func TestSecretsArePinnedAndRedacted(t *testing.T) {
	h := setup(t)
	if err := h.SetSecret(agent("node:a"), "db-password", "x"); !errors.Is(err, authz.ErrForbidden) {
		t.Fatal("non-admin set a secret")
	}
	if err := h.SetSecret(admin(), "db-password", "hunter2-v1"); err != nil {
		t.Fatal(err)
	}
	raw := []byte(strings.Replace(string(stack("app", "docker.io/library/app:1", "")), "port: 80\n", "port: 80\n    secrets: {DB_PASSWORD: db-password}\n", 1))
	h.deploy(t, raw, "")
	r1, _ := h.db.Revision(context.Background(), "app", 1)
	pinned := r1.Spec.Containers["web"].SecretVersions["db-password"]
	if len(pinned) != 64 || strings.Contains(fmt.Sprint(r1), "hunter2") {
		t.Fatal("secret not pinned by hash, or value leaked into the revision")
	}
	_ = h.SetSecret(admin(), "db-password", "hunter2-v2")
	h.rt.logs = "connecting with hunter2-v1\n"
	page, err := h.Logs(admin(), LogQuery{Service: "app"})
	if err != nil || len(page.Lines) != 1 || strings.Contains(page.Lines[0], "hunter2") {
		t.Fatalf("%+v %v", page, err)
	}
	if err = h.DeleteSecret(admin(), "db-password"); err == nil {
		t.Fatal("deleted a secret a running revision uses")
	}
	list, _ := h.ListSecrets(admin())
	if len(list) != 1 || list[0].Name != "db-password" {
		t.Fatal(list)
	}
}

func TestLogPaging(t *testing.T) {
	h := setup(t)
	h.deploy(t, stack("hello", "docker.io/traefik/whoami:1", ""), "")
	lines := []string{}
	for i := range 120 {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	h.rt.logs = strings.Join(lines, "\n") + "\n"
	page, err := h.Logs(admin(), LogQuery{Service: "hello", Tail: 50})
	if err != nil || len(page.Lines) != 50 || page.Lines[49] != "line 119" || page.Next == "" {
		t.Fatalf("%+v %v", page, err)
	}
	older, err := h.Logs(admin(), LogQuery{Service: "hello", Tail: 50, Cursor: page.Next})
	if err != nil || older.Lines[49] != "line 69" {
		t.Fatalf("%+v %v", older, err)
	}
	h.rt.logs += "new line\n"
	if _, err = h.Logs(admin(), LogQuery{Service: "hello", Tail: 50, Cursor: page.Next}); !IsInvalid(err) {
		t.Fatal("stale cursor accepted")
	}
}

func TestEventsAreFilteredByGrant(t *testing.T) {
	h := setup(t)
	h.deploy(t, stack("blog", "docker.io/traefik/whoami:1", ""), "")
	_ = h.SetSecret(admin(), "token", "value")
	o, err := h.Deploy(agent("node:a"), stack("preview-a", "docker.io/traefik/whoami:1", "ttl: 1h\n"), "")
	h.run(t, o, err)
	events, err := h.Events(agent("node:a"), store.EventQuery{})
	if err != nil || len(events) == 0 {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Service != "preview-a" {
			t.Fatalf("agent saw %+v", ev)
		}
	}
	if _, err = h.Events(agent("node:a"), store.EventQuery{Service: "blog"}); !errors.Is(err, authz.ErrForbidden) {
		t.Fatal("agent read another service's events")
	}
}

func TestEventsReachQuietServicesOnABusyHost(t *testing.T) {
	h := setup(t)
	o, err := h.Deploy(agent("node:a"), stack("preview-a", "docker.io/traefik/whoami:1", "ttl: 1h\n"), "")
	h.run(t, o, err)
	ctx := context.Background()
	for i := range 2000 {
		_ = h.db.Event(ctx, "blog", i, "me", "test", "busy")
	}
	events, err := h.Events(agent("node:a"), store.EventQuery{Limit: 100})
	if err != nil || len(events) == 0 {
		t.Fatal(events, err)
	}
	for _, ev := range events {
		if ev.Service != "preview-a" {
			t.Fatalf("agent saw %+v", ev)
		}
	}
	// Paging from before the first event finds the same history.
	paged, err := h.Events(agent("node:a"), store.EventQuery{Since: 1, Limit: 100})
	if err != nil || len(paged) < len(events)-1 {
		t.Fatal(len(paged), len(events), err)
	}
}

func TestPlanShowsKeysNotValues(t *testing.T) {
	h := setup(t)
	raw := []byte(strings.Replace(string(stack("app", "docker.io/library/app:1", "")), "port: 80\n", "port: 80\n    env: {API_KEY: very-secret-env}\n", 1))
	p, err := h.Plan(agent("node:a"), raw)
	if !errors.Is(err, authz.ErrForbidden) {
		t.Fatal("plan visible without read access")
	}
	p, err = h.Plan(admin(), raw)
	if err != nil || !p.MayApply || p.Exists || strings.Contains(fmt.Sprint(p), "very-secret-env") || p.After["web"].EnvKeys[0] != "API_KEY" {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestRestartIsANewRevisionThatFollowsTheUpdateStrategy(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	if _, err := h.Restart(admin(), "hello", ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	h.deploy(t, stack("hello", "docker.io/traefik/whoami:1", ""), "")
	h.rt.upHook = func(r store.Revision) {
		if r.Rev == 2 && !h.rt.running["hello/1"] {
			t.Error("a rolling restart stopped the live revision before its copy was healthy")
		}
	}
	o, err := h.Restart(admin(), "hello", "rs")
	if o = h.run(t, o, err); o.State != store.Succeeded || o.Kind != store.Restart || o.Rev != 2 || h.service(t, "hello").Current != 2 {
		t.Fatalf("%+v", o)
	}
	r1, _ := h.db.Revision(ctx, "hello", 1)
	r2, _ := h.db.Revision(ctx, "hello", 2)
	if r1.Hash != r2.Hash || h.edges.ports["hello"] != r2.Port {
		t.Fatal("restart did not cut over to an exact copy of the live revision")
	}
	if again, err := h.Restart(admin(), "hello", "rs"); err != nil || again.ID != o.ID {
		t.Fatal("restart retry with the same key was not idempotent", err)
	}
	if _, err = h.Restart(agent("node:a"), "hello", ""); !errors.Is(err, authz.ErrForbidden) {
		t.Fatal(err)
	}

	// A recreate service's live revision stops first.
	h.deploy(t, withVolume(stack("db", "docker.io/library/postgres:17", "")), "")
	h.rt.upHook = func(r store.Revision) {
		if r.Rev == 2 && h.rt.running["db/1"] {
			t.Error("a recreate restart started the copy while the old writer was running")
		}
	}
	o, err = h.Restart(admin(), "db", "")
	if o = h.run(t, o, err); o.State != store.Succeeded || h.service(t, "db").Current != 2 || !h.vols.snapshots["db/2"] {
		t.Fatalf("%+v", o)
	}
}

func TestRedeployPinsCurrentSecretValues(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	if err := h.SetSecret(admin(), "db-password", "v1"); err != nil {
		t.Fatal(err)
	}
	raw := []byte(strings.Replace(string(stack("app", "docker.io/library/app:1", "")), "port: 80\n", "port: 80\n    secrets: {DB_PASSWORD: db-password}\n", 1))
	h.deploy(t, raw, "")

	// Nothing changed: a no-op on the live revision.
	o, err := h.Redeploy(admin(), "app", "")
	if o = h.run(t, o, err); o.State != store.Succeeded || o.Kind != store.Deploy || o.Rev != 1 {
		t.Fatalf("%+v", o)
	}
	if revs, _ := h.db.Revisions(ctx, "app"); len(revs) != 1 {
		t.Fatalf("unchanged redeploy left %d revisions", len(revs))
	}

	_ = h.SetSecret(admin(), "db-password", "v2")
	o, err = h.Redeploy(admin(), "app", "")
	if o = h.run(t, o, err); o.State != store.Succeeded || o.Rev != 2 || h.service(t, "app").Current != 2 {
		t.Fatalf("%+v", o)
	}
	r1, _ := h.db.Revision(ctx, "app", 1)
	r2, _ := h.db.Revision(ctx, "app", 2)
	if r1.Spec.Containers["web"].Image != r2.Spec.Containers["web"].Image {
		t.Fatal("redeploy changed the image")
	}
	if v1, v2 := r1.Spec.Containers["web"].SecretVersions["db-password"], r2.Spec.Containers["web"].SecretVersions["db-password"]; v1 == v2 || len(v2) != 64 {
		t.Fatal("redeploy did not pin the current secret value")
	}
}

func TestStopAndStart(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.deploy(t, stack("hello", "docker.io/traefik/whoami:1", ""), "")
	port := h.edges.ports["hello"]

	o, err := h.Stop(admin(), "hello", "stop")
	if o = h.run(t, o, err); o.State != store.Succeeded || o.Kind != store.Stop || o.Rev != 1 {
		t.Fatalf("%+v", o)
	}
	s := h.service(t, "hello")
	if s.Stopped == 0 || s.Health != "" || h.rt.running["hello/1"] || h.edges.ports["hello"] != 0 || !h.edges.nodes["hello"] {
		t.Fatalf("not stopped, or its node went away: %+v", s)
	}
	if again, err := h.Stop(admin(), "hello", "stop"); err != nil || again.ID != o.ID {
		t.Fatal("stop retry with the same key was not idempotent", err)
	}

	// Stopped stays stopped: probes and passes leave it alone, and changes
	// that would run it are refused.
	if _, err = h.probe(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	if err = h.reconcile(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	if h.rt.running["hello/1"] || h.rt.starts["hello/1"] != 1 {
		t.Fatal("a stopped revision was started")
	}
	// A pod with one container down still has its others stopped.
	h.rt.running["hello/1"] = true
	h.rt.partial = true
	if err = h.reconcile(ctx, "hello"); err != nil || h.rt.running["hello/1"] {
		t.Fatal("a partly running stopped revision was left running", err)
	}
	h.rt.partial = false
	var conflict *store.Conflict
	for name, call := range map[string]func() error{
		"stop": func() error { _, err := h.Stop(admin(), "hello", ""); return err },
		"deploy": func() error {
			_, err := h.Deploy(admin(), stack("hello", "docker.io/traefik/whoami:2", ""), "")
			return err
		},
		"restart":  func() error { _, err := h.Restart(admin(), "hello", ""); return err },
		"redeploy": func() error { _, err := h.Redeploy(admin(), "hello", ""); return err },
	} {
		if !errors.As(call(), &conflict) {
			t.Fatal(name, "accepted while stopped")
		}
	}
	plan, err := h.Plan(admin(), stack("hello", "docker.io/traefik/whoami:2", ""))
	if err != nil || plan.MayApply {
		t.Fatalf("plan offers a deploy to a stopped service: %+v", plan)
	}

	o, err = h.Start(admin(), "hello", "")
	if o = h.run(t, o, err); o.State != store.Succeeded || o.Kind != store.Start {
		t.Fatalf("%+v", o)
	}
	if s = h.service(t, "hello"); s.Stopped != 0 || s.Health != store.Healthy || !h.rt.running["hello/1"] || h.edges.ports["hello"] != port {
		t.Fatalf("not started: %+v", s)
	}
	if _, err = h.Start(admin(), "hello", ""); !errors.As(err, &conflict) {
		t.Fatal("started a service that is not stopped")
	}
	if got := h.kinds(t, "hello"); !strings.HasSuffix(got, "stop succeeded start succeeded") {
		t.Fatal(got)
	}

	// A start that fails leaves the service degraded, not its revision
	// failed, and the reconciler restarts it like any live revision.
	o, err = h.Stop(admin(), "hello", "")
	h.run(t, o, err)
	h.rt.unhealthy[1] = true
	o, err = h.Start(admin(), "hello", "")
	if o = h.run(t, o, err); o.State != store.OpFailed || !strings.Contains(o.Reason, "health check timed out") {
		t.Fatalf("%+v", o)
	}
	r1, _ := h.db.Revision(ctx, "hello", 1)
	if s = h.service(t, "hello"); s.Stopped != 0 || s.Health != store.Degraded || !strings.HasPrefix(s.HealthReason, "start failed") || r1.State != store.Live {
		t.Fatalf("%+v %+v", s, r1)
	}
	h.rt.unhealthy[1] = false
	if err = h.reconcile(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	if s = h.service(t, "hello"); s.Health != store.Healthy || h.edges.ports["hello"] != port {
		t.Fatalf("did not recover after a failed start: %+v", s)
	}

	// Deployers may stop and start only services their grant covers, and a
	// stopped service can be deleted.
	o, err = h.Deploy(agent("node:a"), stack("preview-x", "docker.io/traefik/whoami:1", "ttl: 1h\n"), "")
	h.run(t, o, err)
	if _, err = h.Stop(agent("node:a"), "hello", ""); !errors.Is(err, authz.ErrForbidden) {
		t.Fatal(err)
	}
	o, err = h.Stop(agent("node:b"), "preview-x", "")
	h.run(t, o, err)
	o, err = h.Delete(admin(), "preview-x", "")
	if o = h.run(t, o, err); o.State != store.Succeeded {
		t.Fatalf("%+v", o)
	}
}

func TestExtendRestartsTheTTL(t *testing.T) {
	h := setup(t)
	o, err := h.Deploy(agent("node:a"), stack("preview-x", "docker.io/traefik/whoami:1", "ttl: 2h\n"), "")
	h.run(t, o, err)
	h.deploy(t, stack("hello", "docker.io/traefik/whoami:1", ""), "")

	v, err := h.Extend(agent("node:b"), "preview-x")
	if want := time.Now().Add(2 * time.Hour).Unix(); err != nil || v.Expires < want-1 || v.Expires > want+1 {
		t.Fatalf("%+v %v", v, err)
	}
	if got := h.kinds(t, "preview-x"); !strings.HasSuffix(got, "extended") {
		t.Fatal(got)
	}
	if _, err = h.Extend(admin(), "hello"); !IsInvalid(err) {
		t.Fatal("extended a persistent service", err)
	}
	if _, err = h.Extend(agent("node:a"), "hello"); !errors.Is(err, authz.ErrForbidden) {
		t.Fatal(err)
	}
}

func TestGetIncludesAnOlderLiveRevision(t *testing.T) {
	h := setup(t)
	h.deploy(t, stack("hello", "docker.io/traefik/whoami:1", ""), "")
	for range 11 {
		if o := h.deploy(t, stack("hello", "docker.io/library/missing:1", ""), ""); o.State != store.OpFailed {
			t.Fatalf("%+v", o)
		}
	}
	d, err := h.Get(admin(), "hello")
	if err != nil || len(d.Revisions) != 11 || d.Revisions[0].Rev != 12 || d.Revisions[10].Rev != 1 {
		t.Fatalf("%d revisions, %v", len(d.Revisions), err)
	}
}

func TestRoutesAndRawPortsReachTheEdgeWithPlatformEnv(t *testing.T) {
	h := setup(t)
	o := h.deploy(t, []byte(`name: media
routes: [{path: /rtc, container: sfu, port: 7880}]
containers:
  sfu:
    image: docker.io/livekit/livekit-server:1
    env: {INHOUSE_URL: https://override.example}
    ports: [{port: 7882, protocol: udp}, {port: 7881, protocol: tcp}]
  web:
    image: docker.io/traefik/whoami:1
    port: 80
`), "")
	if o.State != store.Succeeded {
		t.Fatalf("%+v", o)
	}
	r, _ := h.db.Revision(context.Background(), "media", 1)
	switched := h.edges.switched["media"]
	if switched.Port != r.Port || len(switched.Ports) != 3 || switched.Ports["udp/7882"] == 0 || switched.Ports["http/7880"] == 0 {
		t.Fatalf("edge got %+v, revision has %+v", switched, r)
	}
	env := h.rt.env["media/1"]
	want := map[string]string{
		"INHOUSE_SERVICE": "media", "INHOUSE_REVISION": "1", "INHOUSE_DNS_NAME": "media.example.ts.net",
		"INHOUSE_URL": "https://media.example.ts.net", "INHOUSE_TAILNET_IPV4": "100.64.0.7", "INHOUSE_TAILNET_IPV6": "fd7a:115c:a1e0::7",
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s=%q, want %q", k, env[k], v)
		}
	}
}

// A long drain keeps the replaced revision serving what it has open, without
// holding up the deploy that replaced it. Once it ends, a pass stops the old
// revision and retires its raw connections before its ports are reused.
func TestStackDrainOutlivesTheDeploy(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	// Any drain longer than a pass interval is left to a later pass.
	h.cfg.Interval = time.Millisecond
	h.deploy(t, stack("calls", "docker.io/traefik/whoami:1", "drain: 2s\n"), "")
	old, _ := h.db.Revision(ctx, "calls", 1)
	start := time.Now()
	o := h.deploy(t, stack("calls", "docker.io/traefik/whoami:two", "drain: 2s\n"), "")
	if o.State != store.Succeeded || time.Since(start) > time.Second {
		t.Fatalf("deploy waited out the drain: %+v after %s", o, time.Since(start))
	}
	draining, _ := h.db.Revision(ctx, "calls", 1)
	if draining.State != store.Draining || !h.rt.running["calls/1"] || len(h.edges.retired) != 0 {
		t.Fatalf("replaced revision stopped early: %+v", draining)
	}
	if until := time.Until(time.Unix(draining.DrainUntil, 0)); until < 0 || until > 3*time.Second {
		t.Fatalf("drain ends in %s, want the stack's 2s", until)
	}
	time.Sleep(time.Until(time.Unix(draining.DrainUntil, 0)) + 10*time.Millisecond)
	if err := h.reconcile(ctx, "calls"); err != nil {
		t.Fatal(err)
	}
	stopped, _ := h.db.Revision(ctx, "calls", 1)
	if stopped.State != store.Stopped || stopped.Port != 0 || h.rt.running["calls/1"] {
		t.Fatalf("%+v", stopped)
	}
	if len(h.edges.retired) != 1 || h.edges.retired[0] != fmt.Sprintf("calls/%d", old.Port) {
		t.Fatal(h.edges.retired)
	}
}

// A recreate update stops the old revision first, so a stack's drain must not
// keep it, and its ports, around afterwards.
func TestRecreateIgnoresStackDrain(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.deploy(t, withVolume(stack("notes", "docker.io/traefik/whoami:1", "drain: 1h\n")), "")
	if o := h.deploy(t, withVolume(stack("notes", "docker.io/traefik/whoami:two", "drain: 1h\n")), ""); o.State != store.Succeeded {
		t.Fatalf("%+v", o)
	}
	old, _ := h.db.Revision(ctx, "notes", 1)
	if old.State != store.Stopped || old.Port != 0 {
		t.Fatalf("replaced recreate revision kept for the stack's drain: %+v", old)
	}
}

// Two revisions must never write the same volumes, whichever one won't stop.
func TestRecreateNeverRunsTwoRevisions(t *testing.T) {
	for _, stuck := range []int{1, 2} {
		h := setup(t)
		raw := withVolume(stack("db", "docker.io/library/postgres:17", ""))
		h.deploy(t, raw, "")
		h.rt.stuck = map[int]bool{stuck: true}
		h.rt.unhealthy = map[int]bool{2: true}
		h.rt.upHook = func(r store.Revision) {
			if other := fmt.Sprintf("db/%d", 3-r.Rev); h.rt.running[other] {
				t.Errorf("started revision %d while %s was running", r.Rev, other)
			}
		}
		ctx := context.Background()
		o, err := h.Deploy(admin(), withVolume(stack("db", "docker.io/library/postgres:18a", "")), "")
		if err != nil {
			t.Fatal(err)
		}
		for range 2 { // a pass reports what it can't stop; the next one tries again
			_ = h.reconcile(ctx, "db")
		}
		if o, err = h.db.Operation(ctx, o.ID); err != nil || o.State != store.OpFailed {
			t.Fatalf("revision %d stuck: %+v %v", stuck, o, err)
		}
		// Once it stops, the live revision comes back.
		h.rt.mu.Lock()
		h.rt.stuck = nil
		h.rt.mu.Unlock()
		live, err := h.db.Revision(ctx, "db", 1)
		if err != nil {
			t.Fatal(err)
		}
		if err = h.revive(ctx, live); err != nil || !h.rt.running["db/1"] || h.rt.running["db/2"] {
			t.Fatalf("revision %d stuck: live revision did not recover: %v %v", stuck, err, h.rt.running)
		}
	}
}

func TestPlanShowsDeviceChanges(t *testing.T) {
	h := setup(t)
	raw := stack("hello", "docker.io/traefik/whoami:1", "")
	h.deploy(t, raw, "")
	withDevice := []byte(strings.Replace(string(raw), "port: 80\n", "port: 80\n    devices: [/dev/net/tun]\n", 1))
	plan, err := h.Plan(admin(), withDevice)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Before["web"].Devices) != 0 || len(plan.After["web"].Devices) != 1 || plan.After["web"].Devices[0] != "/dev/net/tun" {
		t.Fatalf("device changes missing: %+v", plan)
	}
}
