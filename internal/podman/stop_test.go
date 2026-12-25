package podman

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/quinnovator/inhouse/internal/spec"
	"github.com/quinnovator/inhouse/internal/store"
)

// stopServer is a Podman API with one pod, whose stop endpoint answers 304
// without stopping anything unless every container is running, as Podman's
// does.
type stopServer struct {
	mu     sync.Mutex
	status map[string]string // by container ID
	stuck  string            // ignores its stop
	again  string            // its restart policy starts it once more
	stops  []string          // the stop calls, in order
}

func (s *stopServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	labels := map[string]string{"inhouse": "1", "inhouse.service": "hello", "inhouse.revision": "1", "inhouse.spec": "hash"}
	_, path, _ := strings.Cut(r.URL.Path, "/libpod")
	w.Header().Set("Content-Type", "application/json")
	if path == "/pods/svc-hello-r1/json" {
		members := []any{}
		for id := range s.status {
			members = append(members, map[string]string{"Id": id, "Name": "svc-hello-r1-" + id})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "mine", "Labels": labels, "InfraContainerID": "infra", "Containers": members})
		return
	}
	if strings.HasSuffix(path, "/stop") {
		s.stops = append(s.stops, strings.TrimPrefix(path, "/")+"?"+r.URL.RawQuery)
	}
	if path == "/pods/svc-hello-r1/stop" {
		for _, status := range s.status {
			if status != "running" {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		for id := range s.status {
			s.status[id] = "exited"
		}
		return
	}
	id, action, _ := strings.Cut(strings.TrimPrefix(path, "/containers/"), "/")
	switch action {
	case "json":
		status := s.status[id]
		_ = json.NewEncoder(w).Encode(map[string]any{"Pod": "mine", "Config": map[string]any{"Labels": labels}, "State": map[string]any{"Status": status, "Running": status == "running"}})
		if id == s.again && status == "exited" {
			s.status[id], s.again = "running", ""
		}
	case "stop":
		switch {
		case s.status[id] == "exited":
			w.WriteHeader(http.StatusNotModified)
		case id != s.stuck:
			s.status[id] = "exited"
		}
	default:
		http.NotFound(w, r)
	}
}

func stopWith(t *testing.T, s *stopServer) error {
	t.Helper()
	return stopSpec(t, s, map[string]spec.Container{"web": {Port: 80}, "db": {}})
}

func stopSpec(t *testing.T, s *stopServer, containers map[string]spec.Container) error {
	t.Helper()
	server := httptest.NewServer(s)
	defer server.Close()
	p := &Podman{client: &http.Client{Transport: rewriteTransport{server.URL, http.DefaultTransport}}}
	return p.Stop(context.Background(), store.Revision{Service: "hello", Rev: 1, Hash: "hash", Spec: spec.Stack{Containers: containers}})
}

func (s *stopServer) allExited() bool {
	for _, status := range s.status {
		if status != "exited" {
			return false
		}
	}
	return true
}

// With web crashed the pod is degraded and Podman answers its stop with 304
// while db still runs. Taking that for stopped once let two revisions'
// databases write the same files.
func TestStopPartlyRunningPod(t *testing.T) {
	for _, status := range []string{"running", "stopping", "paused"} {
		s := &stopServer{status: map[string]string{"infra": "running", "web": "exited", "db": status}}
		if err := stopWith(t, s); err != nil || !s.allExited() {
			t.Fatalf("db %s: %v, containers %v", status, err, s.status)
		}
	}
}

func TestStopWholePod(t *testing.T) {
	s := &stopServer{status: map[string]string{"infra": "running", "web": "running", "db": "running"}}
	if err := stopWith(t, s); err != nil || !s.allExited() {
		t.Fatalf("%v, containers %v", err, s.status)
	}
}

func TestStopCatchesRestartingContainer(t *testing.T) {
	s := &stopServer{status: map[string]string{"infra": "running", "web": "exited", "db": "running"}, again: "web"}
	if err := stopWith(t, s); err != nil || !s.allExited() {
		t.Fatalf("%v, containers %v", err, s.status)
	}
}

func TestStopFailsWhileContainerRuns(t *testing.T) {
	s := &stopServer{status: map[string]string{"infra": "running", "web": "exited", "db": "running"}, stuck: "db"}
	if err := stopWith(t, s); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("stop of a stuck container returned %v", err)
	}
}

// web needs db until it has stopped, so db must not be told to stop, on its
// own or with the pod, before web has.
func TestStopTimeoutGoesFirst(t *testing.T) {
	s := &stopServer{status: map[string]string{"infra": "running", "web": "running", "db": "running"}}
	err := stopSpec(t, s, map[string]spec.Container{"web": {Port: 80, StopTimeout: "4m"}, "db": {}})
	if err != nil || !s.allExited() {
		t.Fatalf("%v, containers %v", err, s.status)
	}
	if len(s.stops) < 3 || s.stops[0] != "containers/web/stop?timeout=240" || s.stops[1] != "pods/svc-hello-r1/stop?t=5" {
		t.Fatalf("stops in order: %v", s.stops)
	}
}
