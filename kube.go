package main

// The connector's Kubernetes side. It runs on the player's machine and talks to
// the cluster through `kubectl proxy`, so it works with any kubeconfig and
// needs nothing installed in the cluster but the ships themselves. Every ship
// is a Deployment whose pods carry the faf-miner container:
//
//   - In a k3d cluster made for the fleet the connector creates one Deployment
//     per ship in the faf namespace; those pods are just the miner. A sunk
//     ship's Deployment is deleted.
//   - On an attached cluster the player picked existing workloads. The miner is
//     injected as a sidecar into a picked Deployment when a ship is assigned to
//     it, the Deployment is scaled to 0 when the ship sinks, and replicas and
//     sidecar are restored after the game.
//
// Challenges reach a ready miner through the API server's pod proxy, so a ship
// only earns while its pods actually run.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const (
	minerPort = 47800
	// minerContainer names the miner in every ship pod, injected or not.
	minerContainer = "faf-miner"
	manager        = "faf-connector"
	// scaleManager scales attached workloads. It must differ from manager:
	// releasing manager's fields after the game must not drop spec.replicas.
	scaleManager = "faf-connector-scale"
	// shipNamespace holds the miner Deployments of a cluster made for the fleet.
	shipNamespace = "faf"
	// annFleet marks a picked workload with the fleet using it, so a restart
	// finds the picks again and only this fleet's changes get restored.
	annFleet    = "fire-and-forget.app/fleet"
	annShipID   = "fire-and-forget.app/ship-id"
	annReplicas = "fire-and-forget.app/replicas"
	shipLabel   = "fire-and-forget.app/ship"
	partOfLabel = "app.kubernetes.io/part-of"
)

type kube struct {
	// api is the local `kubectl proxy`, which handles authentication.
	api        string
	http       *http.Client
	minerImage string
	// pullPolicy of the miner: Always for a moving tag like latest.
	pullPolicy string
	fleet      string
	// chosen are the workloads the player picked; none in a cluster made for the fleet.
	chosen []workload

	mu sync.Mutex
	// assigned maps ship IDs to the picked workload ("ns/name") each lives in.
	// Ships are provisioned concurrently, so a workload is reserved here before
	// any API call, and two ships can never get the same one.
	assigned map[string]string
	// unusable are picked workloads that are gone or belong to another fleet.
	unusable map[string]bool
}

// withAPI is k with the same fleet and picks, talking through another proxy.
func (k *kube) withAPI(api string) *kube {
	return &kube{api: api, http: k.http, minerImage: k.minerImage, pullPolicy: k.pullPolicy, fleet: k.fleet, chosen: k.chosen}
}

// pullPolicy is Always for an image whose tag moves (latest or none), so nodes
// that cached an older one update. Imported images cannot be pulled at all.
func pullPolicy(image string, imported bool) string {
	if imported {
		return "IfNotPresent"
	}
	slash := strings.LastIndex(image, "/")
	colon := strings.LastIndex(image, ":")
	if colon <= slash || strings.HasSuffix(image, ":latest") {
		return "Always"
	}
	return "IfNotPresent"
}

// shipTarget is the Deployment a ship lives in.
type shipTarget struct {
	namespace, name string
	// selector is the label selector of its pods.
	selector string
	// attached marks a picked workload of the player's, which is never deleted.
	attached bool
}

func (t shipTarget) String() string { return t.namespace + "/" + t.name }

// maxResponse bounds what one API response may be. A cluster-wide list in a
// big cluster can come close; past it, do fails instead of parsing a cut-off body.
const maxResponse = 16 << 20

// do sends one API request; a 404 is reported as an error wrapping errNotFound.
func (k *kube) do(ctx context.Context, method, path, contentType string, body any, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("%s %s: encoding the request: %w", method, path, err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, k.api+path, r)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := k.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil {
		return fmt.Errorf("%s %s: reading the response: %w", method, path, err)
	}
	if len(data) > maxResponse {
		return fmt.Errorf("%s %s: response larger than %d MiB", method, path, maxResponse>>20)
	}
	if res.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%s %s: %w", method, path, errNotFound)
	}
	if res.StatusCode >= 300 {
		var status struct{ Message string }
		if json.Unmarshal(data, &status) == nil && status.Message != "" {
			return fmt.Errorf("%s %s: %s", method, path, status.Message)
		}
		return fmt.Errorf("%s %s: %s", method, path, res.Status)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("%s %s: decoding the response: %w", method, path, err)
		}
	}
	return nil
}

var errNotFound = errors.New("not found")

// apply is a server-side apply as the connector. Fields it applied earlier
// but leaves out now are removed, which is how injected sidecars go away.
func (k *kube) apply(ctx context.Context, path string, obj any) error {
	return k.do(ctx, http.MethodPatch, path+"?fieldManager="+manager+"&force=true",
		"application/apply-patch+yaml", obj, nil)
}

func deploymentPath(namespace, name string) string {
	return "/apis/apps/v1/namespaces/" + namespace + "/deployments/" + name
}

type deployment struct {
	Metadata struct {
		Name        string            `json:"name"`
		Namespace   string            `json:"namespace"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		Replicas *int `json:"replicas"`
		Selector struct {
			MatchLabels map[string]string `json:"matchLabels"`
		} `json:"selector"`
	} `json:"spec"`
	Status struct {
		Replicas      int `json:"replicas"`
		ReadyReplicas int `json:"readyReplicas"`
	} `json:"status"`
}

func (d deployment) target(attached bool) shipTarget {
	keys := slices.Sorted(maps.Keys(d.Spec.Selector.MatchLabels))
	parts := make([]string, len(keys))
	for i, key := range keys {
		parts[i] = key + "=" + d.Spec.Selector.MatchLabels[key]
	}
	return shipTarget{namespace: d.Metadata.Namespace, name: d.Metadata.Name, selector: strings.Join(parts, ","), attached: attached}
}

func (k *kube) getDeployment(ctx context.Context, namespace, name string) (deployment, error) {
	var d deployment
	err := k.do(ctx, http.MethodGet, deploymentPath(namespace, name), "", nil, &d)
	return d, err
}

// loadAssignments learns which picked workloads already carry this fleet's
// ships (a restarted connector), and sets aside those it cannot use.
func (k *kube) loadAssignments(ctx context.Context) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.assigned, k.unusable = map[string]string{}, map[string]bool{}
	for _, w := range k.chosen {
		d, err := k.getDeployment(ctx, w.namespace, w.name)
		switch {
		case err != nil:
			log.Printf("picked workload %s: %v; it will not be used", w, err)
			k.unusable[w.String()] = true
		case d.Metadata.Annotations[annFleet] == k.fleet && d.Metadata.Annotations[annShipID] != "":
			k.assigned[d.Metadata.Annotations[annShipID]] = w.String()
		case d.Metadata.Annotations[annFleet] != "" && d.Metadata.Annotations[annShipID] != "":
			log.Printf("picked workload %s is a ship of fleet %s; it will not be used", w, d.Metadata.Annotations[annFleet])
			k.unusable[w.String()] = true
		}
	}
}

// reserve hands the ship its workload: the one it had, or the first free one.
// It reports whether the workload was newly reserved.
func (k *kube) reserve(shipID string) (string, bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.assigned == nil {
		k.assigned, k.unusable = map[string]string{}, map[string]bool{}
	}
	if key, ok := k.assigned[shipID]; ok {
		return key, false, nil
	}
	taken := map[string]bool{}
	for _, key := range k.assigned {
		taken[key] = true
	}
	for _, w := range k.chosen {
		if key := w.String(); !taken[key] && !k.unusable[key] {
			k.assigned[shipID] = key
			return key, true, nil
		}
	}
	return "", false, fmt.Errorf("all %d picked workloads are in use; restart the connector and pick more", len(k.chosen))
}

// release gives up a reservation that could not be applied, marking the
// workload unusable so the next ship does not try it again.
func (k *kube) release(shipID, key string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.assigned, shipID)
	k.unusable[key] = true
}

func (k *kube) assignment(shipID string) (string, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	key, ok := k.assigned[shipID]
	return key, ok
}

func splitKey(key string) (namespace, name string) {
	namespace, name, _ = strings.Cut(key, "/")
	return namespace, name
}

// ensureNamespace creates the faf namespace for miner Deployments.
func (k *kube) ensureNamespace(ctx context.Context) error {
	return k.apply(ctx, "/api/v1/namespaces/"+shipNamespace, map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata":   map[string]any{"name": shipNamespace, "labels": map[string]string{partOfLabel: "fire-and-forget"}},
	})
}

// minerSpec is the miner container, compliant with the restricted Pod Security
// Standard so it can join workloads in locked-down namespaces too.
func (k *kube) minerSpec() map[string]any {
	return map[string]any{
		"name":            minerContainer,
		"image":           k.minerImage,
		"imagePullPolicy": k.pullPolicy,
		"args":            []string{"--listen", fmt.Sprintf(":%d", minerPort)},
		"ports":           []any{map[string]any{"name": "faf-miner", "containerPort": minerPort}},
		"readinessProbe":  map[string]any{"httpGet": map[string]any{"path": "/healthz", "port": minerPort}, "periodSeconds": 5},
		"resources": map[string]any{
			"requests": map[string]string{"cpu": "250m", "memory": "32Mi"},
			"limits":   map[string]string{"cpu": "1", "memory": "64Mi"},
		},
		"securityContext": map[string]any{
			"runAsNonRoot":             true,
			"runAsUser":                65532,
			"allowPrivilegeEscalation": false,
			"readOnlyRootFilesystem":   true,
			"capabilities":             map[string]any{"drop": []string{"ALL"}},
			"seccompProfile":           map[string]string{"type": "RuntimeDefault"},
		},
	}
}

// createShip gives the ship a Deployment: a picked workload with the miner
// injected, or (with nothing picked) a new miner Deployment.
func (k *kube) createShip(ctx context.Context, shipID, name string) (shipTarget, error) {
	if len(k.chosen) == 0 {
		return k.createMinerDeployment(ctx, shipID, name)
	}
	// A workload that vanished or turned out to be taken is skipped for the next.
	for range k.chosen {
		key, fresh, err := k.reserve(shipID)
		if err != nil {
			return shipTarget{}, err
		}
		ns, wname := splitKey(key)
		d, err := k.getDeployment(ctx, ns, wname)
		if err == nil {
			if owner := d.Metadata.Annotations[annFleet]; owner != "" && owner != k.fleet && d.Metadata.Annotations[annShipID] != "" {
				err = fmt.Errorf("it is a ship of fleet %s", owner)
			} else {
				err = k.applyShip(ctx, d, shipID, "")
			}
		}
		if err == nil {
			return d.target(true), nil
		}
		if !fresh {
			return shipTarget{}, fmt.Errorf("workload %s: %w", key, err)
		}
		log.Printf("workload %s cannot be a ship (%v); trying the next", key, err)
		k.release(shipID, key)
	}
	return shipTarget{}, errors.New("none of the picked workloads can be used; restart the connector and pick others")
}

// applyShip injects the miner into a picked workload and tags it with its ship.
// replicas, when set, records the size to restore after the game.
func (k *kube) applyShip(ctx context.Context, d deployment, shipID, replicas string) error {
	annotations := map[string]string{annShipID: shipID, annFleet: k.fleet}
	if replicas != "" {
		annotations[annReplicas] = replicas
	}
	return k.apply(ctx, deploymentPath(d.Metadata.Namespace, d.Metadata.Name), map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": d.Metadata.Name, "namespace": d.Metadata.Namespace, "annotations": annotations},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
			"containers": []any{k.minerSpec()},
		}}},
	})
}

func (k *kube) createMinerDeployment(ctx context.Context, shipID, name string) (shipTarget, error) {
	labels := map[string]string{partOfLabel: "fire-and-forget", shipLabel: name}
	err := k.apply(ctx, deploymentPath(shipNamespace, name), map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": name, "labels": labels, "annotations": map[string]string{annShipID: shipID}},
		"spec": map[string]any{
			"replicas": 1,
			"selector": map[string]any{"matchLabels": map[string]string{shipLabel: name}},
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels},
				"spec": map[string]any{
					"automountServiceAccountToken": false,
					"containers":                   []any{k.minerSpec()},
				},
			},
		},
	})
	return shipTarget{namespace: shipNamespace, name: name, selector: shipLabel + "=" + name}, err
}

// resolve finds a ship's Deployment again, e.g. after the connector restarted.
func (k *kube) resolve(ctx context.Context, shipID, name string) (shipTarget, error) {
	if len(k.chosen) > 0 {
		key, ok := k.assignment(shipID)
		if !ok {
			return shipTarget{}, errNotFound
		}
		ns, wname := splitKey(key)
		d, err := k.getDeployment(ctx, ns, wname)
		if err != nil {
			return shipTarget{}, err
		}
		return d.target(true), nil
	}
	d, err := k.getDeployment(ctx, shipNamespace, name)
	if err != nil {
		return shipTarget{}, err
	}
	return d.target(false), nil
}

// sinkShip takes the ship down: a picked workload is scaled to 0 (its size is
// kept for the restore), a miner Deployment is deleted. Gone already is fine.
func (k *kube) sinkShip(ctx context.Context, shipID, name string) error {
	t, err := k.resolve(ctx, shipID, name)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !t.attached {
		err := k.do(ctx, http.MethodDelete, deploymentPath(t.namespace, t.name), "application/json",
			map[string]any{"kind": "DeleteOptions", "apiVersion": "v1", "propagationPolicy": "Background"}, nil)
		if errors.Is(err, errNotFound) {
			return nil
		}
		return err
	}
	d, err := k.getDeployment(ctx, t.namespace, t.name)
	if err != nil {
		return err
	}
	replicas := d.Metadata.Annotations[annReplicas]
	if replicas == "" {
		replicas = "1"
		if d.Spec.Replicas != nil {
			replicas = strconv.Itoa(*d.Spec.Replicas)
		}
	}
	if err := k.applyShip(ctx, d, shipID, replicas); err != nil {
		return err
	}
	return k.scale(ctx, t, 0)
}

func (k *kube) scale(ctx context.Context, t shipTarget, replicas int) error {
	return k.do(ctx, http.MethodPatch, deploymentPath(t.namespace, t.name)+"/scale?fieldManager="+scaleManager,
		"application/merge-patch+json", map[string]any{"spec": map[string]any{"replicas": replicas}}, nil)
}

// restore undoes everything the fleet did to a picked workload: its replicas
// come back and the connector's fields (sidecar, annotations) are released.
func (k *kube) restore(ctx context.Context, d deployment) error {
	t := d.target(true)
	if n, err := strconv.Atoi(d.Metadata.Annotations[annReplicas]); err == nil {
		if err := k.scale(ctx, t, n); err != nil {
			return err
		}
	}
	return k.apply(ctx, deploymentPath(t.namespace, t.name), map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": t.name, "namespace": t.namespace},
	})
}

// removeFleet undoes the fleet: picked workloads are restored, miner
// Deployments deleted. One workload failing does not stop the others, and
// doing it twice is harmless.
func (k *kube) removeFleet(ctx context.Context) error {
	if len(k.chosen) > 0 {
		return k.restoreAll(ctx)
	}
	var errs []error
	var list struct {
		Items []deployment `json:"items"`
	}
	base := "/apis/apps/v1/namespaces/" + shipNamespace + "/deployments"
	if err := k.do(ctx, http.MethodGet, base+"?labelSelector="+url.QueryEscape(shipLabel), "", nil, &list); err != nil && !errors.Is(err, errNotFound) {
		errs = append(errs, err)
	}
	for _, d := range list.Items {
		if err := k.do(ctx, http.MethodDelete, base+"/"+d.Metadata.Name, "", nil, nil); err != nil && !errors.Is(err, errNotFound) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// restoreAll restores every workload this fleet changed: the current picks and
// any other Deployment still carrying the fleet's annotation, e.g. one an
// earlier run picked that was not picked again.
func (k *kube) restoreAll(ctx context.Context) error {
	keys := map[string]bool{}
	for _, w := range k.chosen {
		keys[w.String()] = true
	}
	var all struct {
		Items []deployment `json:"items"`
	}
	if err := k.do(ctx, http.MethodGet, "/apis/apps/v1/deployments", "", nil, &all); err != nil {
		log.Printf("cannot list deployments across namespaces (%v); restoring the current picks only", err)
	}
	for _, d := range all.Items {
		if d.Metadata.Annotations[annFleet] == k.fleet {
			keys[d.Metadata.Namespace+"/"+d.Metadata.Name] = true
		}
	}
	var errs []error
	for key := range keys {
		ns, name := splitKey(key)
		d, err := k.getDeployment(ctx, ns, name)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err == nil && d.Metadata.Annotations[annFleet] == k.fleet {
			err = k.restore(ctx, d)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("restoring %s: %w", key, err))
		}
	}
	return errors.Join(errs...)
}

type pod struct {
	Metadata struct{ Name string } `json:"metadata"`
	Spec     struct {
		NodeName string `json:"nodeName"`
	} `json:"spec"`
	Status struct {
		Phase             string `json:"phase"`
		PodIP             string `json:"podIP"`
		ContainerStatuses []struct {
			Name         string `json:"name"`
			Ready        bool   `json:"ready"`
			RestartCount int    `json:"restartCount"`
			State        struct {
				Waiting *struct {
					Reason  string `json:"reason"`
					Message string `json:"message"`
				} `json:"waiting"`
			} `json:"state"`
		} `json:"containerStatuses"`
		Conditions []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"conditions"`
	} `json:"status"`
}

func (p pod) minerReady() bool {
	for _, c := range p.Status.ContainerStatuses {
		if c.Name == minerContainer {
			return c.Ready
		}
	}
	return false
}

// stuckReasons are the reasons a container waits for that do not go away by
// waiting longer: someone has to fix the image, the config or the pod.
var stuckReasons = map[string]bool{
	"ErrImagePull":               true,
	"ImagePullBackOff":           true,
	"InvalidImageName":           true,
	"CrashLoopBackOff":           true,
	"CreateContainerConfigError": true,
}

// minerProblem says why the pod's miner is not running yet, e.g.
// "ImagePullBackOff: ...", or "" when it is merely starting. stuck is true
// when it will not start without help.
func (p pod) minerProblem() (problem string, stuck bool) {
	for _, c := range p.Status.ContainerStatuses {
		if w := c.State.Waiting; c.Name == minerContainer && w != nil && w.Reason != "" && w.Reason != "ContainerCreating" {
			stuck = stuckReasons[w.Reason]
			switch {
			case w.Message == "":
				return w.Reason, stuck
			case w.Reason == "ErrImagePull" || w.Reason == "ImagePullBackOff":
				return w.Reason + ": " + pullCause(w.Message), stuck
			}
			return w.Reason + ": " + w.Message, stuck
		}
	}
	for _, c := range p.Status.Conditions {
		if c.Type == "PodScheduled" && c.Status == "False" && c.Message != "" {
			return "not scheduled: " + c.Message, true
		}
	}
	return "", false
}

// pullCause shortens a failed pull to the image and the cause, which the
// container runtime puts last: `failed to pull and unpack image "x": failed to
// resolve reference "x": ...: 403 Forbidden` becomes `"x": 403 Forbidden`.
func pullCause(msg string) string {
	i := strings.LastIndex(msg, ": ")
	if i < 0 {
		return msg
	}
	cause := msg[i+2:]
	if _, rest, ok := strings.Cut(msg, `"`); ok {
		if image, _, ok := strings.Cut(rest, `"`); ok {
			return image + ": " + cause
		}
	}
	return cause
}

func (k *kube) pods(ctx context.Context, t shipTarget) ([]pod, error) {
	var list struct {
		Items []pod `json:"items"`
	}
	path := "/api/v1/namespaces/" + t.namespace + "/pods?labelSelector=" + url.QueryEscape(t.selector)
	err := k.do(ctx, http.MethodGet, path, "", nil, &list)
	return list.Items, err
}

// shipHealth is what a look at a ship's pods found.
type shipHealth struct {
	// ready while at least one of the ship's pods has a ready miner.
	ready  bool
	detail string
	// stuck: no miner is ready, and none will be without help (a failing
	// image pull, an unschedulable pod, ...).
	stuck bool
}

func (k *kube) shipHealth(ctx context.Context, t shipTarget) shipHealth {
	pods, err := k.pods(ctx, t)
	if err != nil {
		return shipHealth{detail: err.Error()}
	}
	ready := 0
	for _, p := range pods {
		if p.minerReady() {
			ready++
		}
	}
	if ready == 0 {
		for _, p := range pods {
			if problem, stuck := p.minerProblem(); problem != "" {
				return shipHealth{detail: problem, stuck: stuck}
			}
		}
		return shipHealth{detail: fmt.Sprintf("waiting for a ready miner in %s", t)}
	}
	return shipHealth{ready: true, detail: fmt.Sprintf("%d pod(s) mining in %s", ready, t)}
}

// solve forwards a challenge to a ready miner of the ship via the pod proxy.
func (k *kube) solve(ctx context.Context, t shipTarget, seed string, difficulty int) (string, error) {
	pods, err := k.pods(ctx, t)
	if err != nil {
		return "", err
	}
	var name string
	for _, p := range pods {
		if p.minerReady() {
			name = p.Metadata.Name
			break
		}
	}
	if name == "" {
		return "", fmt.Errorf("no ready miner in %s", t)
	}
	var out struct{ Nonce string }
	path := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s:%d/proxy/solve", t.namespace, name, minerPort)
	if err := k.do(ctx, http.MethodPost, path, "application/json",
		map[string]any{"seed": seed, "difficulty": difficulty}, &out); err != nil {
		return "", err
	}
	return out.Nonce, nil
}

// describe is the probe output: the ship's Deployment and pod states.
func (k *kube) describe(ctx context.Context, t shipTarget) (string, bool) {
	var out strings.Builder
	d, err := k.getDeployment(ctx, t.namespace, t.name)
	if err != nil {
		fmt.Fprintf(&out, "deployment %s: %v\n", t, err)
		return out.String(), false
	}
	kind := "miner deployment"
	if t.attached {
		kind = "your workload + faf-miner sidecar"
	}
	fmt.Fprintf(&out, "deployment %s (%s): %d/%d ready\n", t, kind, d.Status.ReadyReplicas, d.Status.Replicas)
	pods, err := k.pods(ctx, t)
	if err != nil {
		fmt.Fprintf(&out, "pods: %v\n", err)
		return out.String(), false
	}
	mining := false
	for _, p := range pods {
		fmt.Fprintf(&out, "pod/%s %s on %s\n", p.Metadata.Name, p.Status.Phase, p.Spec.NodeName)
		for _, c := range p.Status.ContainerStatuses {
			fmt.Fprintf(&out, "  %-10s ready=%t restarts=%d\n", c.Name, c.Ready, c.RestartCount)
		}
		mining = mining || p.minerReady()
	}
	return out.String(), mining
}
