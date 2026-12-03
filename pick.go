package main

// Attaching to an existing cluster: the player picks which of their
// Deployments become ships. The connector injects the miner sidecar into them,
// scales a sunk one to 0 and restores everything after the game.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

type workload struct {
	namespace, name string
	replicas        int
	// fleet is the fleet already using this workload, if any.
	fleet string
}

func (w workload) String() string { return w.namespace + "/" + w.name }

// systemNamespaces never offer ships: breaking them would break the cluster.
var systemNamespaces = map[string]bool{"kube-system": true, "kube-public": true, "kube-node-lease": true}

// listWorkloads returns the Deployments that could become ships. target are
// the kubectl flags selecting the cluster.
func listWorkloads(ctx context.Context, target []string) ([]workload, error) {
	out, err := run(ctx, time.Minute, "kubectl", slices.Concat(target, []string{"get", "deployments", "--all-namespaces", "-o", "json"})...)
	if err != nil {
		return nil, fmt.Errorf("listing deployments: %s", lastLine(out, err))
	}
	var list struct {
		Items []deployment `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("listing deployments: reading kubectl's output: %w", err)
	}
	var ws []workload
	for _, d := range list.Items {
		ns := d.Metadata.Namespace
		if systemNamespaces[ns] || ns == shipNamespace || len(d.Spec.Selector.MatchLabels) == 0 {
			continue
		}
		replicas := 1
		if d.Spec.Replicas != nil {
			replicas = *d.Spec.Replicas
		}
		ws = append(ws, workload{namespace: ns, name: d.Metadata.Name, replicas: replicas, fleet: d.Metadata.Annotations[annFleet]})
	}
	slices.SortFunc(ws, func(a, b workload) int { return strings.Compare(a.String(), b.String()) })
	return ws, nil
}

// previousPicks are the workloads this fleet already uses, so a restart keeps them.
func previousPicks(all []workload, fleet string) []string {
	var names []string
	for _, w := range all {
		if w.fleet == fleet {
			names = append(names, w.String())
		}
	}
	return names
}

// resolveShips looks up the picked workloads ("ns/name,...") in the cluster.
// The interactive pick is in the setup wizard (wizard.go).
func resolveShips(ctx context.Context, target []string, fleet, picks string) ([]workload, error) {
	all, err := listWorkloads(ctx, target)
	if err != nil {
		return nil, err
	}
	byName := map[string]workload{}
	for _, w := range all {
		byName[w.String()] = w
	}
	return resolvePicks(strings.Split(picks, ","), byName, fleet)
}

// usableBy is false for a workload another fleet is using right now: taking
// it over would leave that fleet unable to sink or restore it.
func (w workload) usableBy(fleet string) bool { return w.fleet == "" || w.fleet == fleet }

func resolvePicks(names []string, byName map[string]workload, fleet string) ([]workload, error) {
	var picked []workload
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		w, ok := byName[n]
		if !ok {
			return nil, fmt.Errorf("deployment %s not found (use namespace/name)", n)
		}
		if !w.usableBy(fleet) {
			return nil, fmt.Errorf("%s is a ship of fleet %s", w, w.fleet)
		}
		picked = append(picked, w)
	}
	if len(picked) == 0 {
		return nil, errors.New("no ships picked")
	}
	return picked, nil
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
