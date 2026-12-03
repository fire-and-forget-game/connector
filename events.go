package main

// What the connector reports to the dashboard (dashboard.go) while it runs. In
// --plain mode nobody listens and the log is all there is.

type connState int

const (
	connConnecting connState = iota
	connConnected
	connRetrying
	// connEnded: the backend ended the fleet (the game is over).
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
	// shipReady: a miner is up. Whether it mines is up to the backend (see
	// miningWindow).
	shipReady
	// shipWaiting: the ship had a ready miner before, but has none right now.
	shipWaiting
	// shipStuck: the ship's miner will not start without help (a failing image
	// pull, an unschedulable pod, ...); detail says why.
	shipStuck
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

// miningWindow says when the backend hands the fleet's ready ships challenges:
// only while the enemy takes their turn.
type miningWindow string

const (
	// miningUnknown: the backend did not say (an older one).
	miningUnknown miningWindow = ""
	miningOff     miningWindow = "off"
	// miningSetup: the battle has not started; the other fleet is not online.
	miningSetup  miningWindow = "setup"
	miningClosed miningWindow = "closed"
	miningOpen   miningWindow = "open"
)

type miningEvent struct{ window miningWindow }

// minedEvent: the ship's miner solved a challenge, which earns tokens.
type minedEvent struct{ id string }

func (c config) emit(e any) {
	if c.notify != nil {
		c.notify(e)
	}
}
