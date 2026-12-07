package main

// The setup wizard, shown in a terminal: it asks for whatever the flags leave
// open (token, server, where the fleet runs) and, on an existing cluster,
// which Deployments become ships. Everything it learns ends up in config and
// localOptions, exactly as the flags would have set it, so runLocal does not
// know whether a person or a script started it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"charm.land/huh/v2"
	"charm.land/huh/v2/spinner"
)

const defaultServer = "wss://fire-and-forget.app/tunnel"

type infraKind string

const (
	infraExisting infraKind = "existing"
	infraLocal    infraKind = "k3d"
	infraEKS      infraKind = "eks"
)

func runForm(groups ...*huh.Group) error {
	return huh.NewForm(groups...).WithTheme(huh.ThemeFunc(huh.ThemeCharm)).Run()
}

func runWizard(c *config, o *localOptions) error {
	var fields []huh.Field
	if c.token == "" {
		fields = append(fields, huh.NewInput().
			Title("Pairing code").
			Description("Shown in the game once you deploy your fleet.").
			Value(&c.token).
			Validate(func(s string) error {
				if strings.TrimSpace(s) == "" {
					return errors.New("the pairing code is required")
				}
				return nil
			}))
	}
	if c.server == "" {
		c.server = defaultServer
		fields = append(fields, huh.NewInput().
			Title("WebSocket endpoint").
			Description("The game's tunnel. Keep the default to play on fire-and-forget.app.").
			Value(&c.server).
			Validate(validateServer))
	}
	infra := infraLocal
	switch {
	case o.existing():
		infra = infraExisting
	case o.eks:
		infra = infraEKS
	default:
		fields = append(fields, huh.NewSelect[infraKind]().
			Title("Which infrastructure should run your fleet?").
			Options(
				huh.NewOption("Existing Kubernetes cluster: your Deployments become ships", infraExisting),
				huh.NewOption("New local cluster (k3d): created now, deleted after the game", infraLocal),
				huh.NewOption("New AWS EKS cluster: ~15 minutes, billed to your AWS account", infraEKS),
			).
			Value(&infra).
			Validate(checkTools))
	}
	if len(fields) > 0 {
		if err := runForm(huh.NewGroup(fields...)); err != nil {
			return err
		}
	}
	c.token, c.server = strings.TrimSpace(c.token), strings.TrimSpace(c.server)

	switch infra {
	case infraExisting:
		return setupExisting(o, fleetName(c.token), 0)
	case infraEKS:
		o.eks = true
		return setupEKS(o)
	}
	return nil
}

func validateServer(s string) error {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") || u.Host == "" {
		return errors.New("expected a ws:// or wss:// URL, e.g. " + defaultServer)
	}
	return nil
}

// checkTools fails when the tools an infrastructure needs are missing, so the
// player learns it before anything starts.
func checkTools(kind infraKind) error {
	need := []string{"kubectl"}
	switch kind {
	case infraLocal:
		need = append(need, "k3d")
	case infraEKS:
		need = append(need, "eksctl", "aws")
	}
	var missing []string
	for _, t := range need {
		if _, err := exec.LookPath(t); err != nil {
			missing = append(missing, t)
		}
	}
	if kind == infraLocal && !hasContainerRuntime() {
		missing = append(missing, "Docker or Podman")
	}
	if len(missing) > 0 {
		return fmt.Errorf("needs %s on your PATH", strings.Join(missing, ", "))
	}
	if kind == infraLocal {
		return containerRuntimeProblem()
	}
	return nil
}

func hasContainerRuntime() bool {
	if os.Getenv("DOCKER_HOST") != "" {
		return true
	}
	for _, t := range []string{"docker", "podman"} {
		if _, err := exec.LookPath(t); err == nil {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Existing cluster

// setupExisting asks for the existing cluster and its ships. fleet is empty
// while the game has not made the fleet yet; need is the fleet's size, if known.
func setupExisting(o *localOptions, fleet string, need int) error {
	if o.kubeconfig == "" && o.kubeContext == "" {
		o.kubeconfig = defaultKubeconfig()
		err := runForm(huh.NewGroup(huh.NewInput().
			Title("Kubeconfig file").
			Description("Of the cluster your fleet should run in.").
			Value(&o.kubeconfig).
			Validate(func(s string) error {
				info, err := os.Stat(expandHome(strings.TrimSpace(s)))
				if err != nil || info.IsDir() {
					return errors.New("not a file")
				}
				return nil
			})))
		if err != nil {
			return err
		}
		o.kubeconfig = expandHome(strings.TrimSpace(o.kubeconfig))
	}

	if o.kubeContext == "" {
		contexts, current, err := kubeContexts(o.existingTarget())
		if err != nil {
			return err
		}
		switch len(contexts) {
		case 0:
			return fmt.Errorf("%s has no contexts", o.clusterLabel())
		case 1:
			o.kubeContext = contexts[0]
		default:
			o.kubeContext = current
			err := runForm(huh.NewGroup(huh.NewSelect[string]().
				Title("Which cluster (kubectl context)?").
				Options(huh.NewOptions(contexts...)...).
				Value(&o.kubeContext)))
			if err != nil {
				return err
			}
		}
	}

	if o.ships != "" {
		return nil
	}
	var all []workload
	err := spinner.New().
		Title(" Listing the deployments in " + o.clusterLabel() + "…").
		ActionWithErr(func(ctx context.Context) error {
			var err error
			all, err = listWorkloads(ctx, o.existingTarget())
			return err
		}).
		Run()
	if err != nil {
		return err
	}
	picks, err := pickShips(all, fleet, o.clusterLabel(), need)
	if err != nil {
		return err
	}
	o.ships = strings.Join(picks, ",")
	return nil
}

func defaultKubeconfig() string {
	if env := os.Getenv("KUBECONFIG"); env != "" {
		return filepath.SplitList(env)[0]
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".kube", "config")
	}
	return ""
}

func expandHome(path string) string {
	if rest, ok := strings.CutPrefix(path, "~"); ok && (rest == "" || rest[0] == '/' || rest[0] == filepath.Separator) {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	return path
}

// kubeContexts lists the contexts of the kubeconfig target selects, and the current one.
func kubeContexts(target []string) ([]string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := run(ctx, 30*time.Second, "kubectl", append(slices.Clone(target), "config", "get-contexts", "-o", "name")...)
	if err != nil {
		return nil, "", fmt.Errorf("reading the kubeconfig: %s", lastLine(out, err))
	}
	contexts := strings.Fields(out)
	current, _ := run(ctx, 30*time.Second, "kubectl", append(slices.Clone(target), "config", "current-context")...)
	return contexts, strings.TrimSpace(current), nil
}

// pickShips asks which of the cluster's Deployments become ships. Those this
// fleet used before are picked already, so a restart only needs Enter.
func pickShips(all []workload, fleet, cluster string, need int) ([]string, error) {
	var opts []huh.Option[string]
	hidden := 0
	for _, w := range all {
		if !w.usableBy(fleet) {
			hidden++
			continue
		}
		replicas := fmt.Sprintf("%d replicas", w.replicas)
		if w.replicas == 1 {
			replicas = "1 replica"
		}
		opts = append(opts, huh.NewOption(fmt.Sprintf("%-40s %s", w.String(), replicas), w.String()))
	}
	if len(opts) == 0 {
		if hidden > 0 {
			return nil, fmt.Errorf("every deployment in %s is in use by another fleet", cluster)
		}
		return nil, fmt.Errorf("no deployments in %s to turn into ships (system namespaces are skipped)", cluster)
	}
	desc := "Each one gets the faf-miner sidecar (a rolling restart), is scaled to 0 when its ship sinks,\n" +
		"and is restored after the game. Pick at least as many as your fleet has ships."
	if need > 0 {
		desc = strings.Replace(desc, "as many as your fleet has ships", fmt.Sprintf("%d, one per ship", need), 1)
	}
	if hidden > 0 {
		desc += fmt.Sprintf("\n%d deployment(s) are hidden because another fleet uses them.", hidden)
	}
	var picks []string
	if fleet != "" {
		picks = previousPicks(all, fleet)
	}
	err := runForm(huh.NewGroup(huh.NewMultiSelect[string]().
		Title("Which deployments become ships?").
		Description(desc).
		Options(opts...).
		Value(&picks).
		Filterable(true).
		Height(min(len(opts)+2, 16)).
		Validate(func(p []string) error {
			if len(p) == 0 {
				return errors.New("pick at least one (space selects)")
			}
			if len(p) < need {
				return fmt.Errorf("pick at least %d, one per ship (%d picked)", need, len(p))
			}
			return nil
		})))
	return picks, err
}

// ---------------------------------------------------------------------------
// AWS EKS

type awsIdentity struct {
	Account string `json:"Account"`
	Arn     string `json:"Arn"`
}

func setupEKS(o *localOptions) error {
	profile := os.Getenv("AWS_PROFILE")
	if profiles := awsProfiles(); len(profiles) > 0 {
		opts := []huh.Option[string]{huh.NewOption("Default credentials (environment, default profile, instance role)", "")}
		for _, p := range profiles {
			opts = append(opts, huh.NewOption(p, p))
		}
		err := runForm(huh.NewGroup(huh.NewSelect[string]().
			Title("Which AWS profile pays for the cluster?").
			Options(opts...).
			Value(&profile)))
		if err != nil {
			return err
		}
	}
	if profile != "" {
		// eksctl and the aws CLI (also for kubectl's tokens) all read it.
		os.Setenv("AWS_PROFILE", profile)
	}

	if o.region == "" {
		o.region = awsConfigRegion()
	}
	err := runForm(huh.NewGroup(huh.NewInput().
		Title("AWS region").
		Description("Where the cluster runs, e.g. eu-central-1.").
		Value(&o.region).
		Validate(func(s string) error {
			if strings.TrimSpace(s) == "" {
				return errors.New("the region is required")
			}
			return nil
		})))
	if err != nil {
		return err
	}
	o.region = strings.TrimSpace(o.region)

	id, err := checkAWSCredentials(profile, o.region)
	if err != nil {
		return err
	}
	create := true
	err = runForm(huh.NewGroup(huh.NewConfirm().
		Title("Create the EKS cluster?").
		Description(fmt.Sprintf("Account %s as %s, region %s.\n"+
			"It takes about 15 minutes, and AWS bills this account for it (about $0.10/h for the\n"+
			"control plane, plus the nodes). The connector deletes it after the game.", id.Account, id.Arn, o.region)).
		Affirmative("Create it").
		Negative("Cancel").
		Value(&create)))
	if err != nil {
		return err
	}
	if !create {
		return huh.ErrUserAborted
	}
	return nil
}

func awsProfiles() []string {
	out, err := run(context.Background(), 15*time.Second, "aws", "configure", "list-profiles")
	if err != nil {
		return nil
	}
	return strings.Fields(out)
}

func awsConfigRegion() string {
	if r := os.Getenv("AWS_REGION"); r != "" {
		return r
	}
	out, err := run(context.Background(), 15*time.Second, "aws", "configure", "get", "region")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// checkAWSCredentials asks AWS who the credentials belong to and, until they
// work, offers to sign in.
func checkAWSCredentials(profile, region string) (awsIdentity, error) {
	withProfile := func(args ...string) []string {
		if profile != "" {
			args = append(args, "--profile", profile)
		}
		return args
	}
	for {
		var id awsIdentity
		err := spinner.New().
			Title(" Checking your AWS credentials…").
			ActionWithErr(func(ctx context.Context) error {
				out, err := run(ctx, 30*time.Second, "aws", "sts", "get-caller-identity", "--output", "json", "--region", region)
				if err != nil {
					return errors.New(lastLine(out, err))
				}
				return json.Unmarshal([]byte(out), &id)
			}).
			Run()
		if err == nil {
			return id, nil
		}

		next := "sso"
		err = runForm(huh.NewGroup(
			huh.NewNote().
				Title("Your AWS credentials do not work").
				Description(err.Error()),
			huh.NewSelect[string]().
				Title("What now?").
				Options(
					huh.NewOption("Sign in with AWS SSO (aws sso login)", "sso"),
					huh.NewOption("Enter access keys (aws configure)", "configure"),
					huh.NewOption("Check again", "retry"),
					huh.NewOption("Cancel", "cancel"),
				).
				Value(&next)))
		if err != nil {
			return awsIdentity{}, err
		}
		switch next {
		case "sso":
			runInteractive("aws", withProfile("sso", "login")...)
		case "configure":
			runInteractive("aws", withProfile("configure")...)
		case "cancel":
			return awsIdentity{}, huh.ErrUserAborted
		}
	}
}

// runInteractive hands the terminal to a command, e.g. a sign-in.
func runInteractive(name string, args ...string) {
	cmd := exec.Command(name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "%s %s: %v\n", name, strings.Join(args, " "), err)
	}
}
