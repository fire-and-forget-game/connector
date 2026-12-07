# faf-connector

The connector and miner of [Fire & Forget](https://github.com/fire-and-forget-game/app), a Battleship game whose ships are real Kubernetes workloads.

- `faf-connector` runs on the player's machine. It dials the game's backend, creates (or attaches to) the fleet's cluster, runs one Deployment per ship, reports whether each ship's miner is ready and forwards the backend's mining challenges to it. It talks to the cluster through `kubectl proxy`, so any kubeconfig works, and the backend never sees cloud or cluster credentials.
- `faf-miner` (`miner/`) is the container in every ship pod. It solves the proof-of-work challenges the connector hands it.

## Install

The installers fetch the release for your platform and check it against `SHA256SUMS`. `FAF_VERSION=v0.1.0` pins a release and `FAF_INSTALL_DIR` picks the directory.

```bash
curl -fsSL https://fire-and-forget.app/connector | sh        # Linux, macOS
irm https://fire-and-forget.app/connector.ps1 | iex          # Windows PowerShell
```

The scripts are `install.sh` and `install.ps1` in this repository. You also need `kubectl`, plus Docker or Podman and [k3d](https://k3d.io) for a new local cluster, or [eksctl](https://eksctl.io) and the aws CLI for EKS.

## Use

```bash
faf-connector play                               # play the whole game in this terminal
faf-connector                                    # asks for everything below
faf-connector --server … --eks [--region R]      # a new AWS EKS Auto Mode cluster
faf-connector --server … --context <ctx>         # an existing cluster (or --kubeconfig <file>)
faf-connector --server …                         # a new k3d cluster
```

In a terminal the connector asks for whatever the flags leave open: the pairing code the game shows, the endpoint, which infrastructure to use, then the kubeconfig, context and ships of an existing cluster, or the AWS profile and region of an EKS one (it checks the credentials and offers `aws sso login` before anything is billed). A dashboard then shows the connection, every ship with its hull, hits and mining, and the log. `q` stops the connector after asking, Ctrl-C stops it right away, and a second Ctrl-C quits without cleaning up.

Without a terminal, or with `--plain`, it only logs and needs the flags. Set `FAF_TOKEN` or pipe the pairing code in; `--token` works too, but other users on the machine can read command-line arguments.

```bash
faf-connector --plain --server … --context <ctx> --ships shop/web,shop/worker
```

When the game ends the backend retires the pairing code, and the connector deletes the cluster it made or restores the workloads it borrowed. Ctrl-C does the same (`--keep` keeps everything), and running the command again with the same code resumes a fleet whose game is still active.

### Play in the terminal

`faf-connector play` is a complete game client for the terminal: it creates or joins a game (`--server` picks the site, default fire-and-forget.app), lets you place the fleet on a board with the arrow keys, deploys it and plays the battle with shots and power-ups, while it runs the fleet's connector itself, so one terminal is all a player needs. Terminal and browser players can play against each other. Before the game it asks where the fleet runs, as above, or whether you run the connector elsewhere and only need its pairing code. The captain ID behind your bank, your name and the running game are kept in your user config directory (`fire-and-forget/client.json`): Ctrl-C leaves a game, which removes your fleet, and `faf-connector play` resumes it; `q` abandons it.

### New cluster: k3d or EKS

The connector creates a cluster named after the token: k3d by default, or with `--eks` an [EKS Auto Mode](https://docs.aws.amazon.com/eks/latest/userguide/automode.html) cluster using the AWS credentials of the machine. Every ship is a new Deployment in the `faf` namespace whose pod is just the miner; a sunk ship's Deployment is deleted, and the cluster is deleted after the game. An EKS cluster takes about 15 minutes to create and AWS bills it to that account (about $0.10/h for the control plane, plus the nodes).

### Existing cluster

With `--context` or `--kubeconfig` the connector lists your Deployments (system namespaces are skipped) and you pick which become ships, or pass `--ships namespace/name,…`. Each picked Deployment:

- gets the `faf-miner` sidecar when a ship is assigned to it (a rolling restart; the miner listens on port 47800),
- is scaled to 0 when its ship sinks,
- gets its replicas back and loses the sidecar after the game.

The cluster and everything else in it stay untouched. It must be able to pull the miner image from GHCR. Workloads managed by GitOps (Argo CD, Flux) may have the sidecar reverted.

## Development

Requirements: Go 1.26+, [GoReleaser](https://goreleaser.com) for the release builds.

| File                                                                | What it does                                                |
| ------------------------------------------------------------------- | ----------------------------------------------------------- |
| `main.go`                                                           | Flags, the tunnel session and the messages with the backend |
| `local.go`, `eks.go`, `pick.go`, `kube.go`                          | The cluster: k3d, EKS, picked workloads, the Kubernetes API |
| `wizard.go`, `dashboard.go`, `events.go`                            | The setup questions and the live dashboard (Charm)          |
| `play.go`, `game.go`, `gamenet.go`, `gameui.go`, `gameview.go`      | `faf-connector play`: the game client for the terminal      |
| `miner/`, `pow/`                                                    | The miner and the proof of work it solves                   |

```bash
go test -race ./...                                    # tests
goreleaser build --snapshot --clean --single-target    # the connector for your platform, into dist/
goreleaser release --snapshot --clean                  # everything without publishing, miner image included
```

A connector built locally runs the latest released miner. To try miner changes, build a snapshot, which loads the image into Docker as `goreleaser.ko.local`, and pass `--import` (k3d only):

```bash
goreleaser release --snapshot --clean
go run . --miner-image goreleaser.ko.local:latest --import --server ws://localhost:8080/tunnel
```

The wire protocol is defined by the backend, in [`src/server/modules/tunnel/model.ts`](https://github.com/fire-and-forget-game/app/blob/main/src/server/modules/tunnel/model.ts). The connector and the backend release independently, so a change to the protocol must keep working with the other side's previous version.

## Releases

Releases are automated with [release-please](https://github.com/googleapis/release-please). Commits on `main` follow [Conventional Commits](https://www.conventionalcommits.org), and because pull requests are squash-merged, the PR title is the commit message, which `.github/workflows/pr-title.yml` checks. On every push to `main`, `.github/workflows/release.yml` keeps a **Release PR** open that bumps the version (`feat` is a minor bump, `fix` a patch, and `!` a breaking change; below 1.0 breaking changes also bump the minor version) and writes `CHANGELOG.md`.

Merging the Release PR tags `vX.Y.Z` and creates the GitHub release. The workflow then publishes it through `.github/workflows/connector.yml` and GoReleaser: the binaries and `SHA256SUMS` on the release, with build provenance, and `ghcr.io/fire-and-forget-game/faf-miner` with an SBOM, tagged with the same version and `latest`. A connector vX.Y.Z runs `faf-miner:X.Y.Z`. Pushes and pull requests only run the tests and build a snapshot (the binaries are kept as a workflow artifact).

```bash
gh attestation verify faf-connector-linux-amd64 --repo fire-and-forget-game/connector   # check a download
```

To publish (or retry) a release that already has a tag, run the **Connector** workflow by hand and enter the tag.

One-time setup:

- The release GitHub App must be installed on this repository, with the variable `RELEASE_APP_ID` and the secret `RELEASE_APP_PRIVATE_KEY` set (repository or organisation level). The App creates the Release PR, so that it gets CI like any other PR.
- The miner image must be **public** on GHCR (package settings → change visibility), since clusters pull it without credentials. A package is created by the first release, so do this after it.
