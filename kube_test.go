package main

import (
	"encoding/json"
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
	rest, isDeployment := strings.CutPrefix(path, deployments)
	switch {
	case path == "/apis/apps/v1/deployments":
		var items []any
		for name, d := range f.deployments {
			items = append(items, f.json(name, d))
		}
		json.NewEncoder(w).Encode(map[string]any{"items": items})
	case isDeployment:
		name, sub, _ := strings.Cut(rest, "/")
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
	k.loadAssignments(t.Context())
	return k
}

func TestAttachedShipLifecycle(t *testing.T) {
	f := newFakeAPI("web")
	k := testKube(t, f, "web")
	ctx := t.Context()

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
	if ok, _ := k.shipReady(ctx, target); !ok {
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

	// A second round on the same connector can reuse the restored workload for a new ship ID.
	target2, err := k.createShip(ctx, "ship-round-2", "faf-y-0-carrier")
	if err != nil {
		t.Fatalf("second round createShip failed: %v", err)
	}
	if target2.String() != "shop/web" || web.annotations[annShipID] != "ship-round-2" {
		t.Errorf("second round target=%v annotations=%v", target2, web.annotations)
	}
}

func TestConcurrentShipsGetDistinctWorkloads(t *testing.T) {
	f := newFakeAPI("a", "b", "c", "d", "e")
	f.delay = 20 * time.Millisecond
	k := testKube(t, f, "a", "b", "c", "d", "e")

	targets := make(chan string, 5)
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Go(func() {
			ship := string(rune('1' + i))
			tgt, err := k.createShip(t.Context(), "ship-"+ship, "faf-x-"+ship)
			if err != nil {
				t.Error(err)
				return
			}
			targets <- tgt.String()
		})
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
	ctx := t.Context()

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

	if err := k.removeFleet(t.Context()); err != nil {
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

	tgt, err := k.createShip(t.Context(), "ship-1", "ship-1")
	if err != nil || tgt.name != "mine" {
		t.Fatalf("createShip = %v, %v; want shop/mine", tgt, err)
	}
	if f.deployments["theirs"].annotations[annFleet] != "faf-9999" {
		t.Error("another fleet's workload was taken over")
	}
}

func TestShipWorkRunsInOrder(t *testing.T) {
	ctx := t.Context()
	s := &session{queues: map[string]chan func(){}, ctx: ctx, fleetCtx: ctx}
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
	if got := pull.minerProblem(); got != `ImagePullBackOff: Back-off pulling image "ghcr.io/x/faf-miner:latest"` || !stuck(got) {
		t.Errorf("image pull: %q", got)
	}
	denied := parse(`{"containerStatuses":[{"name":"faf-miner","state":{"waiting":{"reason":"ErrImagePull","message":"failed to pull and unpack image \"ghcr.io/x/faf-miner:latest\": failed to resolve reference \"ghcr.io/x/faf-miner:latest\": failed to authorize: failed to fetch anonymous token: unexpected status from GET request to https://ghcr.io/token?scope=x: 403 Forbidden"}}}]}`)
	if got := denied.minerProblem(); got != "ErrImagePull: ghcr.io/x/faf-miner:latest: 403 Forbidden" {
		t.Errorf("denied pull: %q", got)
	}
	if got := parse(`{"containerStatuses":[{"name":"faf-miner","state":{"waiting":{"reason":"ContainerCreating"}}}]}`).minerProblem(); got != "" {
		t.Errorf("a starting container is no problem: %q", got)
	}
	unscheduled := parse(`{"conditions":[{"type":"PodScheduled","status":"False","message":"0/1 nodes are available: insufficient cpu"}]}`)
	if got := unscheduled.minerProblem(); got != "not scheduled: 0/1 nodes are available: insufficient cpu" {
		t.Errorf("unscheduled: %q", got)
	}
}

func TestDesiredReplicas(t *testing.T) {
	for _, tc := range []struct {
		replicas *int
		want     int
	}{
		{nil, 1},
		{new(0), 0},
		{new(3), 3},
	} {
		var d deployment
		d.Spec.Replicas = tc.replicas
		if got := d.desiredReplicas(); got != tc.want {
			t.Errorf("desiredReplicas() = %d, want %d", got, tc.want)
		}
	}
}
