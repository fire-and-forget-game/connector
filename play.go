package main

// `faf-connector play`: the whole game in the terminal. Before the game screen
// (gameui.go) opens, it asks who you are, which game to play and where your
// fleet runs; then it plays like the browser and runs the fleet's connector
// itself, so one terminal is all a player needs.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"charm.land/huh/v2"
	"charm.land/huh/v2/spinner"
)

const defaultSite = "https://fire-and-forget.app"

// infraExternal: the fleet's connector runs elsewhere, the game only shows its pairing code.
const infraExternal infraKind = "external"

func runPlay(ctx context.Context, server string, o localOptions) error {
	st := loadClientState()
	if server == "" {
		server = defaultSite
		err := runForm(huh.NewGroup(huh.NewInput().
			Title("Game server").
			Description("Keep the default to play on fire-and-forget.app.").
			Value(&server).
			Validate(func(s string) error { _, err := gameBase(s); return err })))
		if err != nil {
			return err
		}
	}
	base, err := gameBase(server)
	if err != nil {
		return err
	}
	api := newGameAPI(base)

	var (
		cfg    serverConfig
		bank   float64
		resume *gameSummary
	)
	err = spinner.New().
		Title(" Connecting to " + base + "…").
		ActionWithErr(func(ctx context.Context) error {
			var err error
			if cfg, err = api.config(ctx); err != nil {
				return fmt.Errorf("reaching %s: %w", base, err)
			}
			bank, _ = api.bank(ctx, st.CaptainID)
			if s := st.Session; s != nil && s.Base == base {
				if sum, err := api.summary(ctx, s.GameID); err == nil && sum.Phase != "finished" {
					resume = &sum
				}
			}
			return nil
		}).
		Run()
	if err != nil {
		return err
	}

	choice := "new"
	opts := []huh.Option[string]{huh.NewOption("New game", "new"), huh.NewOption("Join a game", "join")}
	if resume != nil {
		choice = "resume"
		opts = append([]huh.Option[string]{huh.NewOption(fmt.Sprintf("Resume game %s (%s)", resume.ID, strings.Join(resume.Players, " vs ")), "resume")}, opts...)
	}
	name := st.Name
	if name == "" {
		name = os.Getenv("USER")
	}
	fleetSize := min(max(5, cfg.MinFleet), cfg.MaxFleet)
	var sizes []huh.Option[int]
	for n := cfg.MinFleet; n <= cfg.MaxFleet; n++ {
		sizes = append(sizes, huh.NewOption(fmt.Sprintf("%d ships (%s)", n, fleetNames(cfg.fleetFor(n))), n))
	}
	code := ""
	err = runForm(
		huh.NewGroup(
			huh.NewInput().Title("Your name").Value(&name).Placeholder("Admiral"),
			huh.NewSelect[string]().
				Title("Game").
				Description(fmt.Sprintf("Bank: %s tokens, earned by surviving ships and spent on prepaid power-ups.", tokens(bank))).
				Options(opts...).
				Value(&choice),
		),
		huh.NewGroup(huh.NewSelect[int]().
			Title("Ships per player").
			Description("Every ship is a real pod in your cluster.").
			Options(sizes...).
			Value(&fleetSize)).
			WithHideFunc(func() bool { return choice != "new" }),
		huh.NewGroup(huh.NewInput().
			Title("Game code").
			Description("The opponent who created the game sees it.").
			Value(&code).
			Validate(func(s string) error {
				if strings.TrimSpace(s) == "" {
					return errors.New("the game code is required")
				}
				return nil
			})).
			WithHideFunc(func() bool { return choice != "join" }),
	)
	if err != nil {
		return err
	}
	name, code = strings.TrimSpace(name), strings.TrimSpace(code)

	if choice == "join" {
		sum, err := api.summary(ctx, code)
		if err != nil {
			return fmt.Errorf("game %s: %w", code, err)
		}
		if !sum.Joinable {
			return fmt.Errorf("game %s cannot be joined (%s, players: %s)", code, sum.Phase, strings.Join(sum.Players, ", "))
		}
		fleetSize = sum.FleetSize
	} else if choice == "resume" {
		fleetSize = resume.FleetSize
	}

	// Ask where the fleet runs before taking a seat, so cancelling here does
	// not leave a game behind.
	external, err := choosePlayInfra(&o, fleetSize)
	if err != nil {
		return err
	}

	var seat seated
	switch choice {
	case "resume":
		s := st.Session
		seat = seated{GameID: s.GameID, PlayerID: s.PlayerID, Secret: s.Secret}
	case "join":
		seat, err = api.join(ctx, code, name, st.CaptainID)
	default:
		seat, err = api.create(ctx, name, st.CaptainID, fleetSize)
	}
	if err != nil {
		return err
	}
	st.Name = name
	st.Session = &savedSession{Base: base, GameID: seat.GameID, PlayerID: seat.PlayerID, Secret: seat.Secret}
	st.save()

	finished, err := runGameUI(ctx, base, cfg, seat, o, external)
	if finished {
		// Nothing left to resume.
		st.Session = nil
		st.save()
	}
	return err
}

// choosePlayInfra asks where the fleet runs and sets o up for runLocal. It
// returns true when the player runs the connector elsewhere.
func choosePlayInfra(o *localOptions, fleetSize int) (bool, error) {
	switch {
	case o.existing():
		return false, setupExisting(o, "", fleetSize)
	case o.eks:
		return false, setupEKS(o)
	}
	kind := infraLocal
	err := runForm(huh.NewGroup(huh.NewSelect[infraKind]().
		Title("Where should your fleet run?").
		Description("This terminal runs the fleet's connector for you, with your own credentials.").
		Options(
			huh.NewOption("New local cluster (k3d): created now, deleted after the game", infraLocal),
			huh.NewOption("Existing Kubernetes cluster: your Deployments become ships", infraExisting),
			huh.NewOption("New AWS EKS cluster: ~15 minutes, billed to your AWS account", infraEKS),
			huh.NewOption("Somewhere else: I run faf-connector with the pairing code myself", infraExternal),
		).
		Value(&kind).
		Validate(func(k infraKind) error {
			if k == infraExternal {
				return nil
			}
			return checkTools(k)
		})))
	if err != nil {
		return false, err
	}
	switch kind {
	case infraExisting:
		return false, setupExisting(o, "", fleetSize)
	case infraEKS:
		o.eks = true
		return false, setupEKS(o)
	case infraExternal:
		return true, nil
	}
	return false, nil
}

func fleetNames(fleet []fleetSlot) string {
	names := make([]string, len(fleet))
	for i, s := range fleet {
		names[i] = s.Name
	}
	return strings.Join(names, ", ")
}

// tokens formats a token amount; mining can make it fractional.
func tokens(n float64) string { return strconv.FormatFloat(n, 'f', -1, 64) }
