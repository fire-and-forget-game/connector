package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDeployment is one Deployment in the fake cluster, namespace "shop".
type fakeDeployment struct {
	annotations map[string]string
	replicas    int
}

// fakeAPI is a tiny stand-in for `kubectl proxy`: Deployments in namespace
// "shop" (pods labelled app=<name>, one ready pod each), and a log of writes.
type fakeAPI struct {
	mu          sync.Mutex
	deployments map[string]*fakeDeployment
	writes      []string
	// delay slows every apply down, so concurrent provisions overlap.
	delay time.Duration
}

func newFakeAPI(names ...string) *fakeAPI {
	f := &fakeAPI{deployments: map[string]*fakeDeployment{}}
	for _, n := range names {
		f.deployments[n] = &fakeDeployment{replicas: 3}
	}
	return f
}

func (f *fakeAPI) json(name string, d *fakeDeployment) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"name": name, "namespace": "shop", "annotations": d.annotations},
		"spec":     map[string]any{"replicas": d.replicas, "selector": map[string]any{"matchLabels": map[string]string{"app": name}}},
	}
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.Method == http.MethodPatch && f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	path := r.URL.Path
	if r.Method != http.MethodGet {
		f.writes = append(f.writes, r.Method+" "+path+"?"+r.URL.RawQuery+" "+string(body))
	}
	const deployments = "/apis/apps/v1/namespaces/shop/deployments/"
	switch {
	case path == "/apis/apps/v1/deployments":
		var items []any
		for name, d := range f.deployments {
			items = append(items, f.json(name, d))
		}
		json.NewEncoder(w).Encode(map[string]any{"items": items})
	case strings.HasPrefix(path, deployments):
		name, sub, _ := strings.Cut(strings.TrimPrefix(path, deployments), "/")
		d := f.deployments[name]
		if d == nil {
			http.NotFound(w, r)
			return
		}
		switch {
		case sub == "scale":
			var scale struct {
				Spec struct{ Replicas int } `json:"spec"`
			}
			json.Unmarshal(body, &scale)
			d.replicas = scale.Spec.Replicas
			w.Write([]byte("{}"))
		case r.Method == http.MethodPatch:
			var applied struct {
				Metadata struct {
					Annotations map[string]string `json:"annotations"`
				} `json:"metadata"`
			}
			json.Unmarshal(body, &applied)
			d.annotations = applied.Metadata.Annotations // apply semantics: what we leave out goes away
			w.Write([]byte("{}"))
		default:
			json.NewEncoder(w).Encode(f.json(name, d))
		}
	case path == "/api/v1/namespaces/shop/pods":
		app := strings.TrimPrefix(r.URL.Query().Get("labelSelector"), "app=")
		json.NewEncoder(w).Encode(map[string]any{"items": []any{map[string]any{
			"metadata": map[string]any{"name": app + "-1"},
			"status": map[string]any{"containerStatuses": []any{
				map[string]any{"name": app, "ready": true},
				map[string]any{"name": minerContainer, "ready": true},
			}},
		}}})
	case strings.HasSuffix(path, ":47800/proxy/solve"):
		w.Write([]byte(`{"nonce":"42"}`))
	default:
		http.NotFound(w, r)
	}
}

func testKube(t *testing.T, f *fakeAPI, picks ...string) *kube {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	k := &kube{api: srv.URL, http: srv.Client(), minerImage: "reg/faf-miner:1", pullPolicy: "IfNotPresent", fleet: "faf-1234"}
	for _, p := range picks {
		k.chosen = append(k.chosen, workload{namespace: "shop", name: p})
	}
	k.loadAssignments(context.Background())
	return k
}

func TestAttachedShipLifecycle(t *testing.T) {
	f := newFakeAPI("web")
	k := testKube(t, f, "web")
	ctx := context.Background()

	target, err := k.createShip(ctx, "ship-a", "faf-x-0-carrier")
	if err != nil {
		t.Fatal(err)
	}
	if !target.attached || target.String() != "shop/web" {
		t.Fatalf("target = %+v", target)
	}
	if inject := f.writes[0]; !strings.Contains(inject, `"name":"faf-miner"`) || !strings.Contains(inject, "fieldManager=faf-connector") {
		t.Errorf("injection = %s", inject)
	}
	web := f.deployments["web"]
	if web.annotations[annShipID] != "ship-a" || web.annotations[annFleet] != "faf-1234" {
		t.Errorf("annotations after inject = %v", web.annotations)
	}
	if !k.shipHealth(ctx, target).ready {
		t.Error("ship with a ready miner should be ready")
	}
	if nonce, err := k.solve(ctx, target, "seed", 4); err != nil || nonce != "42" {
		t.Errorf("solve = %q, %v", nonce, err)
	}
	if _, err := k.createShip(ctx, "ship-b", "faf-x-1-sub"); err == nil {
		t.Error("ship-b got a workload that ship-a already uses")
	}

	if err := k.sinkShip(ctx, "ship-a", "faf-x-0-carrier"); err != nil {
		t.Fatal(err)
	}
	if web.replicas != 0 || web.annotations[annReplicas] != "3" {
		t.Errorf("after sink: replicas=%d annotations=%v", web.replicas, web.annotations)
	}
	if last := f.writes[len(f.writes)-1]; !strings.Contains(last, "fieldManager="+scaleManager) {
		t.Errorf("scaling must use its own field manager: %s", last)
	}

	if err := k.removeFleet(ctx); err != nil {
		t.Fatal(err)
	}
	if web.replicas != 3 {
		t.Errorf("replicas after restore = %d, want 3", web.replicas)
	}
	if release := f.writes[len(f.writes)-1]; strings.Contains(release, "faf-miner") || len(web.annotations) != 0 {
		t.Errorf("restore must release the sidecar and annotations: %s / %v", release, web.annotations)
	}
}

func TestConcurrentShipsGetDistinctWorkloads(t *testing.T) {
	f := newFakeAPI("a", "b", "c", "d", "e")
	f.delay = 20 * time.Millisecond
	k := testKube(t, f, "a", "b", "c", "d", "e")

	targets := make(chan string, 5)
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ship := string(rune('1' + i))
			tgt, err := k.createShip(context.Background(), "ship-"+ship, "faf-x-"+ship)
			if err != nil {
				t.Error(err)
				return
			}
			targets <- tgt.String()
		}()
	}
	wg.Wait()
	close(targets)
	seen := map[string]bool{}
	for tgt := range targets {
		if seen[tgt] {
			t.Errorf("two ships got %s", tgt)
		}
		seen[tgt] = true
	}
	if len(seen) != 5 {
		t.Errorf("got %d distinct workloads, want 5", len(seen))
	}
}

func TestVanishedWorkloadIsSkippedAndTheRestRestored(t *testing.T) {
	f := newFakeAPI("a", "b")
	k := testKube(t, f, "gone", "a", "b")
	ctx := context.Background()

	for _, ship := range []string{"ship-1", "ship-2"} {
		if _, err := k.createShip(ctx, ship, ship); err != nil {
			t.Fatalf("%s: %v", ship, err)
		}
	}
	if err := k.sinkShip(ctx, "ship-1", "ship-1"); err != nil {
		t.Fatal(err)
	}
	delete(f.deployments, "b") // deleted mid-game
	if err := k.removeFleet(ctx); err != nil {
		t.Fatalf("one missing workload must not fail the restore: %v", err)
	}
	if a := f.deployments["a"]; a.replicas != 3 || len(a.annotations) != 0 {
		t.Errorf("a not restored: replicas=%d annotations=%v", a.replicas, a.annotations)
	}
}

func TestRestoreCoversEarlierRunsPicks(t *testing.T) {
	f := newFakeAPI("old", "new")
	f.deployments["old"].annotations = map[string]string{annFleet: "faf-1234", annShipID: "ship-1", annReplicas: "2"}
	f.deployments["old"].replicas = 0
	k := testKube(t, f, "new") // this run picked something else

	if err := k.removeFleet(context.Background()); err != nil {
		t.Fatal(err)
	}
	if old := f.deployments["old"]; old.replicas != 2 || len(old.annotations) != 0 {
		t.Errorf("earlier pick not restored: replicas=%d annotations=%v", old.replicas, old.annotations)
	}
}

func TestOtherFleetsWorkloadIsNotTaken(t *testing.T) {
	f := newFakeAPI("theirs", "mine")
	f.deployments["theirs"].annotations = map[string]string{annFleet: "faf-9999", annShipID: "their-ship"}
	k := testKube(t, f, "theirs", "mine")

	tgt, err := k.createShip(context.Background(), "ship-1", "ship-1")
	if err != nil || tgt.name != "mine" {
		t.Fatalf("createShip = %v, %v; want shop/mine", tgt, err)
	}
	if f.deployments["theirs"].annotations[annFleet] != "faf-9999" {
		t.Error("another fleet's workload was taken over")
	}
}

func TestShipWorkRunsInOrder(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &session{queues: map[string]chan func(){}, ctx: ctx}
	var mu sync.Mutex
	var order []string
	done := make(chan struct{})
	s.inOrder("ship", func() {
		time.Sleep(30 * time.Millisecond) // a slow provision
		mu.Lock()
		order = append(order, "provision")
		mu.Unlock()
	})
	s.inOrder("ship", func() {
		mu.Lock()
		order = append(order, "destroy")
		mu.Unlock()
		close(done)
	})
	<-done
	if strings.Join(order, ",") != "provision,destroy" {
		t.Errorf("order = %v", order)
	}
}

func TestPullPolicy(t *testing.T) {
	for image, want := range map[string]string{
		"ghcr.io/x/faf-miner:latest":   "Always",
		"ghcr.io/x/faf-miner":          "Always",
		"localhost:5000/faf-miner":     "Always",
		"ghcr.io/x/faf-miner:1.2.3":    "IfNotPresent",
		"localhost:5000/faf-miner:1.0": "IfNotPresent",
	} {
		if got := pullPolicy(image, false); got != want {
			t.Errorf("pullPolicy(%s) = %s, want %s", image, got, want)
		}
	}
	if pullPolicy("goreleaser.ko.local:latest", true) != "IfNotPresent" {
		t.Error("imported images cannot be pulled")
	}
}

func TestMinerProblem(t *testing.T) {
	parse := func(status string) pod {
		var p pod
		if err := json.Unmarshal([]byte(`{"status":`+status+`}`), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	pull := parse(`{"containerStatuses":[{"name":"faf-miner","state":{"waiting":{"reason":"ImagePullBackOff","message":"Back-off pulling image \"ghcr.io/x/faf-miner:latest\""}}}]}`)
	if got, stuck := pull.minerProblem(); got != `ImagePullBackOff: Back-off pulling image "ghcr.io/x/faf-miner:latest"` || !stuck {
		t.Errorf("image pull: %q, stuck %v", got, stuck)
	}
	denied := parse(`{"containerStatuses":[{"name":"faf-miner","state":{"waiting":{"reason":"ErrImagePull","message":"failed to pull and unpack image \"ghcr.io/x/faf-miner:latest\": failed to resolve reference \"ghcr.io/x/faf-miner:latest\": failed to authorize: failed to fetch anonymous token: unexpected status from GET request to https://ghcr.io/token?scope=x: 403 Forbidden"}}}]}`)
	if got, stuck := denied.minerProblem(); got != "ErrImagePull: ghcr.io/x/faf-miner:latest: 403 Forbidden" || !stuck {
		t.Errorf("denied pull: %q, stuck %v", got, stuck)
	}
	if got, stuck := parse(`{"containerStatuses":[{"name":"faf-miner","state":{"waiting":{"reason":"ContainerCreating"}}}]}`).minerProblem(); got != "" || stuck {
		t.Errorf("a starting container is no problem: %q, stuck %v", got, stuck)
	}
	// A reason that may pass by itself is reported, but not as stuck.
	if got, stuck := parse(`{"containerStatuses":[{"name":"faf-miner","state":{"waiting":{"reason":"PodInitializing","message":"init containers running"}}}]}`).minerProblem(); got != "PodInitializing: init containers running" || stuck {
		t.Errorf("initializing: %q, stuck %v", got, stuck)
	}
	unscheduled := parse(`{"conditions":[{"type":"PodScheduled","status":"False","message":"0/1 nodes are available: insufficient cpu"}]}`)
	if got, stuck := unscheduled.minerProblem(); got != "not scheduled: 0/1 nodes are available: insufficient cpu" || !stuck {
		t.Errorf("unscheduled: %q, stuck %v", got, stuck)
	}
}

func TestDoErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing":
			w.WriteHeader(http.StatusNotFound)
		case "/huge":
			w.Write([]byte(`{"items":[`))
			item := []byte(`"xxxxxx",`) // 9 bytes, so 1/8 more than the limit in total
			for range maxResponse / 8 {
				w.Write(item)
			}
			w.Write([]byte(`"x"]}`))
		case "/garbage":
			w.Write([]byte(`{"items":`))
		}
	}))
	defer srv.Close()
	k := &kube{api: srv.URL, http: srv.Client()}
	ctx := context.Background()

	// A 404 still matches errNotFound, and says which request it was.
	if err := k.do(ctx, http.MethodGet, "/missing", "", nil, nil); !errors.Is(err, errNotFound) || !strings.Contains(err.Error(), "GET /missing") {
		t.Errorf("404: %v", err)
	}
	var out struct{ Items []string }
	if err := k.do(ctx, http.MethodGet, "/huge", "", nil, &out); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("an oversized response must fail as such, not as cut-off JSON: %v", err)
	}
	if err := k.do(ctx, http.MethodGet, "/garbage", "", nil, &out); err == nil || !strings.Contains(err.Error(), "GET /garbage: decoding the response") {
		t.Errorf("bad JSON: %v", err)
	}
}
