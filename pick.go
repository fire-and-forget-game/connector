package main

// Attaching to an existing cluster: the player picks which of their
// Deployments become ships. The connector injects the miner sidecar into them,
// scales a sunk one to 0 and restores everything after the game.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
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

// listWorkloads returns the Deployments that could become ships.
func listWorkloads(ctx context.Context, kctx string) ([]workload, error) {
	out, err := run(ctx, time.Minute, "kubectl", "--context", kctx, "get", "deployments", "--all-namespaces", "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("listing deployments in %s: %s", kctx, lastLine(out, err))
	}
	var list struct {
		Items []deployment `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, err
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
	sort.Slice(ws, func(i, j int) bool { return ws[i].String() < ws[j].String() })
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

// chooseWorkloads asks which workloads become ships, unless --ships says so.
func chooseWorkloads(ctx context.Context, kctx, fleet, flagValue string, in io.Reader) ([]workload, error) {
	all, err := listWorkloads(ctx, kctx)
	if err != nil {
		return nil, err
	}
	byName := map[string]workload{}
	for _, w := range all {
		byName[w.String()] = w
	}
	if flagValue != "" {
		return resolvePicks(strings.Split(flagValue, ","), byName, fleet)
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("no deployments in %s to turn into ships (system namespaces are skipped)", kctx)
	}
	previous := previousPicks(all, fleet)

	fmt.Printf("\nDeployments in %s:\n", kctx)
	for i, w := range all {
		note := ""
		if w.fleet != "" && w.fleet != fleet {
			note = "  (in use by fleet " + w.fleet + ")"
		}
		fmt.Printf("  %2d) %-50s %d replica(s)%s\n", i+1, w, w.replicas, note)
	}
	fmt.Println(`
Picked deployments become ships: each gets the faf-miner sidecar (a rolling
restart), is scaled to 0 when its ship sinks, and gets its replicas back and
loses the sidecar when the game ends. Pick at least as many as your fleet has.`)
	if len(previous) > 0 {
		fmt.Printf("Press Enter to keep your previous picks (%s).\n", strings.Join(previous, ", "))
	}
	fmt.Print("Ships (numbers, e.g. 1,3,4, or 'all'): ")
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	line = strings.TrimSpace(line)
	switch {
	case line == "" && len(previous) > 0:
		return resolvePicks(previous, byName, fleet)
	case line == "":
		return nil, errors.New("no ships picked")
	case line == "all":
		var free []workload
		for _, w := range all {
			if w.usableBy(fleet) {
				free = append(free, w)
			}
		}
		if len(free) == 0 {
			return nil, errors.New("every deployment is in use by another fleet")
		}
		return free, nil
	}
	var picked []workload
	seen := map[int]bool{}
	for _, field := range strings.FieldsFunc(line, func(r rune) bool { return r == ',' || r == ' ' }) {
		n, err := strconv.Atoi(field)
		if err != nil || n < 1 || n > len(all) {
			return nil, fmt.Errorf("%q is not one of the numbers above", field)
		}
		if w := all[n-1]; !w.usableBy(fleet) {
			return nil, fmt.Errorf("%s is a ship of fleet %s", w, w.fleet)
		}
		if !seen[n] {
			seen[n] = true
			picked = append(picked, all[n-1])
		}
	}
	return picked, nil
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
