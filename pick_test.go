package main

import "testing"

func TestPreviousPicksAreThisFleets(t *testing.T) {
	all := []workload{
		{namespace: "shop", name: "web", fleet: "faf-1234"},
		{namespace: "shop", name: "worker"},
		{namespace: "blog", name: "app", fleet: "faf-9999"},
	}
	if got := previousPicks(all, "faf-1234"); len(got) != 1 || got[0] != "shop/web" {
		t.Errorf("previousPicks = %v", got)
	}
}

func TestWithRegion(t *testing.T) {
	if got := withRegion("", "get", "cluster"); len(got) != 2 {
		t.Errorf("no region should add nothing: %v", got)
	}
	if got := withRegion("eu-central-1", "get"); got[1] != "--region" || got[2] != "eu-central-1" {
		t.Errorf("withRegion = %v", got)
	}
}

func TestResolvePicks(t *testing.T) {
	byName := map[string]workload{"shop/web": {namespace: "shop", name: "web", replicas: 3}}
	if got, err := resolvePicks([]string{" shop/web "}, byName, "faf-1234"); err != nil || len(got) != 1 {
		t.Fatalf("resolvePicks = %v, %v", got, err)
	}
	if _, err := resolvePicks([]string{"shop/nope"}, byName, "faf-1234"); err == nil {
		t.Error("unknown deployment accepted")
	}
	byName["shop/theirs"] = workload{namespace: "shop", name: "theirs", fleet: "faf-9999"}
	if _, err := resolvePicks([]string{"shop/theirs"}, byName, "faf-1234"); err == nil {
		t.Error("another fleet's ship accepted")
	}
}

func TestTargetSelector(t *testing.T) {
	var d deployment
	d.Metadata.Namespace, d.Metadata.Name = "shop", "web"
	d.Spec.Selector.MatchLabels = map[string]string{"tier": "frontend", "app": "web"}
	if got := d.target(true); got.selector != "app=web,tier=frontend" || got.String() != "shop/web" || !got.attached {
		t.Errorf("target = %+v", got)
	}
}

func TestDefaultMinerImage(t *testing.T) {
	defer func(v string) { version = v }(version)
	for v, want := range map[string]string{
		"1.2.3":             "ghcr.io/fire-and-forget-game/faf-miner:1.2.3",
		"dev":               "ghcr.io/fire-and-forget-game/faf-miner:latest",
		"0.0.1-dev.7673f7e": "ghcr.io/fire-and-forget-game/faf-miner:latest",
	} {
		version = v
		if got := defaultMinerImage(); got != want {
			t.Errorf("version %s: %s, want %s", v, got, want)
		}
	}
}
