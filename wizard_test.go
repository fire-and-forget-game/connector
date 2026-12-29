package main

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
)

func TestShipPickerRequiresIndividualSelection(t *testing.T) {
	var picks []string
	picker := shipPicker("Deployments", huh.NewOptions("shop/web", "monitoring/metrics"), "", &picks)
	huh.NewForm(huh.NewGroup(picker))
	picker.Focus()
	picker.Update(tea.KeyPressMsg{Code: 'a', Mod: tea.ModCtrl})
	if len(picks) != 0 {
		t.Fatalf("Ctrl+A selected %v", picks)
	}
	picker.Update(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	if len(picks) != 1 || picks[0] != "shop/web" {
		t.Fatalf("Space selected %v", picks)
	}
}

func TestShipConfirmationDefaultsToCancel(t *testing.T) {
	var confirmed bool
	field := shipConfirmation("dev", []string{"shop/web", "shop/api"}, &confirmed)
	huh.NewForm(huh.NewGroup(field))
	field.Focus()
	for _, want := range []string{"dev", "shop/web", "shop/api", "rolling restart", "zero"} {
		if !strings.Contains(field.View(), want) {
			t.Errorf("missing %q in %s", want, field.View())
		}
	}
	field.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if confirmed {
		t.Fatal("Enter confirmed without opting in")
	}
}

func TestNamespaceChoices(t *testing.T) {
	all := []workload{
		{namespace: "shop", name: "web", fleet: "ours"},
		{namespace: "shop", name: "api", fleet: "ours"},
		{namespace: "shop", name: "db", fleet: "theirs"},
		{namespace: "other", name: "web", fleet: "theirs"},
		{namespace: "monitoring", name: "metrics"},
	}
	groups, selected := namespaceChoices(all, "ours")
	if len(groups) != 2 || len(groups["shop"]) != 2 || len(groups["monitoring"]) != 1 {
		t.Fatalf("unexpected available deployments: %v", groups)
	}
	if len(selected) != 1 || selected[0] != "shop" {
		t.Fatalf("resume selected %v", selected)
	}
	_, selected = namespaceChoices(all, "new")
	if len(selected) != 0 {
		t.Fatalf("new fleet selected %v", selected)
	}
}

func TestSingleDeploymentVisible(t *testing.T) {
	var picks []string
	picker := shipPicker("Which deployments become ships?", huh.NewOptions("monitoring/prometheus"), "First line\nSecond line", &picks)
	form := huh.NewForm(huh.NewGroup(picker)).WithWidth(100).WithHeight(24)
	form.Init()
	if !strings.Contains(form.View(), "monitoring/prometheus") {
		t.Fatalf("deployment hidden:\n%s", form.View())
	}
}
