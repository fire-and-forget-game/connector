package main

// What the connector reports to the dashboard (dashboard.go) while it runs. In
// --plain mode nobody listens and the log is all there is.

type connState int

const (
	connConnecting connState = iota
	connConnected
	connRetrying
	// connEnded: the backend terminated the session (shutdown or expired token).
	connEnded
)

type connEvent struct {
	state  connState
	detail string
}

// phaseEvent says what the connector is busy with outside the game: creating
// or deleting the cluster, restoring workloads, ...; "" once the fleet docked.
type phaseEvent struct{ text string }

type shipPhase int

const (
	shipProvisioning shipPhase = iota
	shipBooting
	shipMining
	// shipWaiting: the ship mined before, but has no ready miner right now.
	shipWaiting
	shipFailed
	shipSinking
	shipSunk
)

// shipEvent updates one ship: phase and detail always, the other fields only
// when set (a status update does not know the ship's label, for example).
type shipEvent struct {
	id, name string
	phase    shipPhase
	// target is the ship's Deployment ("namespace/name"); detail says why it
	// is not mining, or what failed.
	target, detail string
	label          string
	length, hits   int
}

type damageEvent struct {
	id   string
	hits int
}

// minedEvent: the ship's miner solved a challenge, which earns tokens.
type minedEvent struct{ id string }

// fleetClearedEvent: a game ended and its ships were wiped; the connector stays
// connected and ready for the next game.
type fleetClearedEvent struct{}

func (c config) emit(e any) {
	if c.notify != nil {
		c.notify(e)
	}
}
