package main

// The live dashboard, shown in a terminal once the wizard is done: the
// connection, the fleet's ships (hull, damage, mining) and the log, until the
// game ends or the player stops the connector. runLocal does the work in the
// background and reports through config.notify (events.go).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

const maxLogLines = 500

type logMsg struct {
	at   time.Time
	text string
}

// doneMsg: runLocal returned, the fleet is gone (or kept, with --keep).
type doneMsg struct{ err error }

type shipRow struct {
	id, name, label, target, detail string
	length, hits, mined             int
	phase                           shipPhase
}

type dashboard struct {
	// where describes what runs the fleet, cleanup what stopping does to it.
	where, cleanup, server string
	cancel                 context.CancelFunc
	st                     styles
	spin                   spinner.Model
	width, height          int

	conn   connEvent
	window miningWindow
	// connErr is why the last connection attempt failed, until one succeeds.
	connErr string
	phase   string
	ships   map[string]*shipRow
	logs    []logMsg

	confirming, stopping, forced bool
	// failed: runLocal returned an error, which stays on screen until a key.
	failed bool
	err    error
}

func runDashboard(ctx context.Context, cancel context.CancelFunc, c config, o localOptions) error {
	d := newDashboard(c, o, cancel, lipgloss.HasDarkBackground(os.Stdin, os.Stdout))
	p := tea.NewProgram(d)
	// The terminal belongs to the dashboard now: logs and tool output go to it.
	// (Nothing in Update may log: Send would wait for Update itself.)
	out := &lineWriter{send: func(line string) { p.Send(logMsg{time.Now(), line}) }}
	log.SetFlags(0)
	log.SetOutput(out)
	toolOutput = out
	c.notify = func(e any) { p.Send(e) }

	go func() { p.Send(doneMsg{runRecovered(func() error { return runLocal(ctx, c, o) })}) }()
	_, runErr := p.Run()

	log.SetOutput(os.Stderr)
	log.SetFlags(log.LstdFlags)
	fmt.Println(d.summary())
	if p, ok := errors.AsType[*panicError](d.err); ok {
		// For the bug report; too long for the dashboard.
		os.Stderr.Write(p.stack)
	}
	switch {
	case runErr != nil:
		return runErr
	case d.forced:
		return errors.New("quit without cleaning up: run the connector again with the same token and stop it to remove the fleet")
	}
	return d.err
}

// panicError is a panic of the connector's work, caught so the dashboard can
// give the terminal back before the program ends.
type panicError struct {
	value any
	stack []byte
}

func (e *panicError) Error() string { return fmt.Sprintf("internal error: %v", e.value) }

// runRecovered runs fn and turns a panic into a *panicError: the program would
// otherwise die with the terminal still in the dashboard's raw mode.
func runRecovered(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = &panicError{r, debug.Stack()}
		}
	}()
	return fn()
}

func newDashboard(c config, o localOptions, cancel context.CancelFunc, isDark bool) *dashboard {
	fleet := fleetName(c.token)
	d := &dashboard{
		server: c.server,
		cancel: cancel,
		st:     newStyles(isDark),
		conn:   connEvent{connConnecting, c.server},
		phase:  "Getting ready",
		ships:  map[string]*shipRow{},
	}
	switch {
	case o.existing():
		d.where = "fleet " + fleet + " on " + o.clusterLabel()
		d.cleanup = "restore your workloads"
	case o.eks:
		d.where = "fleet " + fleet + " on a new EKS cluster in " + o.region
		d.cleanup = "delete the EKS cluster"
	default:
		d.where = "fleet " + fleet + " on a new k3d cluster"
		d.cleanup = "delete the k3d cluster"
	}
	if o.keep {
		d.cleanup = "keep the fleet's cluster and workloads (--keep)"
	}
	d.spin = spinner.New(spinner.WithSpinner(spinner.MiniDot), spinner.WithStyle(d.st.accent))
	return d
}

func (d *dashboard) Init() tea.Cmd { return d.spin.Tick }

func (d *dashboard) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		d.width, d.height = msg.Width, msg.Height
	case tea.KeyPressMsg:
		return d, d.key(msg.String())
	case spinner.TickMsg:
		var cmd tea.Cmd
		d.spin, cmd = d.spin.Update(msg)
		return d, cmd
	case logMsg:
		d.logs = append(d.logs, msg)
		if len(d.logs) > maxLogLines {
			d.logs = slices.Clone(d.logs[len(d.logs)-maxLogLines:])
		}
	case connEvent:
		d.conn = msg
		switch msg.state {
		case connRetrying:
			d.connErr = msg.detail
		case connConnected:
			d.connErr = ""
		case connEnded:
			// The backend hands out no more challenges.
			d.window = miningUnknown
		}
	case phaseEvent:
		d.phase = msg.text
	case shipEvent:
		d.updateShip(msg)
	case miningEvent:
		d.window = msg.window
	case damageEvent:
		if s := d.ships[msg.id]; s != nil {
			s.hits = msg.hits
		}
	case minedEvent:
		if s := d.ships[msg.id]; s != nil {
			s.mined++
		}
	case doneMsg:
		d.err = msg.err
		if d.err == nil || d.stopping {
			return d, tea.Quit
		}
		// Keep the error on screen. Quitting right away would also leave the
		// terminal's answers to Bubble Tea's start-up queries in the shell.
		d.failed, d.phase = true, ""
	}
	return d, nil
}

func (d *dashboard) key(k string) tea.Cmd {
	switch {
	case d.failed:
		return tea.Quit
	case k == "ctrl+c" && d.stopping:
		d.forced = true
		return tea.Quit
	case k == "ctrl+c", d.confirming && (k == "y" || k == "enter"):
		d.confirming, d.stopping = false, true
		d.phase = "Stopping"
		d.cancel()
	case d.confirming:
		d.confirming = false
	case k == "q" && !d.stopping:
		d.confirming = true
	}
	return nil
}

func (d *dashboard) updateShip(e shipEvent) {
	s := d.ships[e.id]
	if s == nil {
		s = &shipRow{id: e.id}
		d.ships[e.id] = s
	}
	s.phase, s.detail = e.phase, e.detail
	if e.name != "" {
		s.name = e.name
	}
	if e.target != "" {
		s.target = e.target
	}
	if e.label != "" {
		s.label = e.label
	}
	if e.length > 0 {
		s.length = e.length
	}
	if e.hits > 0 {
		s.hits = e.hits
	}
}

// sortedShips orders the ships as the fleet does: by slot, which leads their names.
func (d *dashboard) sortedShips() []*shipRow {
	rows := make([]*shipRow, 0, len(d.ships))
	for _, s := range d.ships {
		rows = append(rows, s)
	}
	slices.SortFunc(rows, func(a, b *shipRow) int { return strings.Compare(a.name, b.name) })
	return rows
}

// ---------------------------------------------------------------------------
// Rendering

func (d *dashboard) View() tea.View {
	v := tea.NewView(d.render())
	v.AltScreen = true
	v.WindowTitle = "faf-connector"
	return v
}

func (d *dashboard) size() (int, int) {
	w, h := d.width, d.height
	if w <= 0 {
		w = 80
	}
	if h <= 0 {
		h = 24
	}
	return w, h
}

// minLogLines is how much of the log the ships leave visible.
const minLogLines = 3

func (d *dashboard) render() string {
	w, h := d.size()
	parts := []string{d.header(w)}
	switch {
	case d.failed:
		parts = append(parts, d.st.bad.Width(w).Render("✗ "+d.err.Error()))
	case d.phase != "":
		parts = append(parts, d.spin.View()+" "+d.st.warn.Render(d.phase))
	}
	switch {
	case d.conn.state == connEnded && d.conn.detail != "":
		parts = append(parts, d.st.faint.Width(w).Render("■ "+d.conn.detail))
	case d.conn.state != connConnected && d.connErr != "":
		parts = append(parts, d.st.warn.Width(w).Render("↻ "+d.connErr))
	}
	footer := d.footer(w)
	used := lipgloss.Height(footer)
	for _, p := range parts {
		used += lipgloss.Height(p)
	}
	// The ships and the log each come with a blank line, a heading and two
	// borders around their lines.
	const frame = 4
	ships := d.shipsBox(w, max(h-used-2*frame-minLogLines, 1))
	used += 1 + lipgloss.Height(ships)
	// The log gets the rest, down to a line on a very short terminal.
	parts = append(parts, "", ships, "", d.logBox(w, max(h-used-frame, 1)), footer)
	return lipgloss.JoinVertical(lipgloss.Left, parts...)
}

func (d *dashboard) header(w int) string {
	title := d.st.title.Render("FIRE & FORGET") + d.st.faint.Render("  connector "+version)
	status := ansi.Truncate(d.connBadge(), max(w-lipgloss.Width(title)-1, 0), "…")
	gap := max(w-lipgloss.Width(title)-lipgloss.Width(status), 1)
	where := d.st.faint.Render(ansi.Truncate(d.where+" · "+d.server, w, "…"))
	return title + strings.Repeat(" ", gap) + status + "\n" + where
}

func (d *dashboard) connBadge() string {
	switch d.conn.state {
	case connConnected:
		return d.st.ok.Render("● connected")
	case connRetrying:
		return d.st.warn.Render("↻ reconnecting")
	case connEnded:
		return d.st.faint.Render("■ game over")
	}
	return d.st.warn.Render("◌ connecting")
}

// shipsBox shows the ships in at most maxLines lines, and how many did not fit.
func (d *dashboard) shipsBox(w, maxLines int) string {
	inner := w - d.st.box.GetHorizontalFrameSize()
	rows := d.sortedShips()
	ready, mined := 0, 0
	for _, s := range rows {
		mined += s.mined
		if s.phase == shipReady {
			ready++
		}
	}
	heading := d.st.heading.Render("Ships")
	if len(rows) > 0 {
		summary := fmt.Sprintf("%d/%d ready", ready, len(rows))
		if w := d.windowText(); w != "" {
			summary += " · " + w
		}
		heading += d.st.faint.Render(fmt.Sprintf("  %s · %d solved", summary, mined))
	}
	var lines []string
	for i, s := range rows {
		ship := d.shipLines(s, inner)
		limit := maxLines
		if i < len(rows)-1 {
			limit-- // keep a line to say how many more there are
		}
		if len(lines)+len(ship) > limit {
			lines = append(lines, pad(d.st.faint.Render(fmt.Sprintf("+%d more (enlarge the terminal to see them)", len(rows)-i)), inner))
			break
		}
		lines = append(lines, ship...)
	}
	if len(lines) == 0 {
		lines = append(lines, pad(d.st.faint.Render("No ships yet: the game assigns them once both fleets are deployed."), inner))
	}
	return heading + "\n" + d.st.box.Render(strings.Join(lines, "\n"))
}

// maxReasonLines caps the reason shown under a stuck or failed ship; the log
// has all of it.
const maxReasonLines = 2

// shipLines is the ship's row, and under it why it is stuck or failed, which
// the row has no room for.
func (d *dashboard) shipLines(s *shipRow, width int) []string {
	lines := []string{d.shipLine(s, width)}
	if !s.troubled() || s.detail == "" {
		return lines
	}
	const indent = "  "
	reason := strings.Split(ansi.Wrap(s.detail, max(width-len(indent), 1), " "), "\n")
	if len(reason) > maxReasonLines {
		reason = reason[:maxReasonLines]
		reason[maxReasonLines-1] += "…"
	}
	for _, l := range reason {
		lines = append(lines, pad(indent+d.st.bad.Render(l), width))
	}
	return lines
}

// troubled is true for a ship that needs the player's help.
func (s *shipRow) troubled() bool { return s.phase == shipStuck || s.phase == shipFailed }

// shipLine is one ship: state, name, hull with its hits, what it runs in (or
// why it does not mine) and how many challenges it solved.
func (d *dashboard) shipLine(s *shipRow, width int) string {
	symbol, state, style := d.phaseLook(s.phase)
	label := s.label
	if label == "" {
		label = displayName(s.name)
	}
	name := d.st.bold.Render(label)
	if s.phase == shipSunk {
		name = d.st.faint.Strikethrough(true).Render(label)
	}
	// A troubled ship's reason gets lines of its own (shipLines).
	info := d.st.faint.Render(s.target)
	if s.detail != "" && (s.phase == shipWaiting || s.phase == shipBooting) {
		info = d.st.warn.Render(s.detail)
	}
	mined := d.st.faint.Render(fmt.Sprintf("%5d ◆", s.mined))
	fixed := 2 + 13 + 7 + 11 + lipgloss.Width(mined) + 1
	return style.Render(symbol) + " " +
		pad(name, 13) +
		pad(d.hull(s), 7) +
		pad(style.Render(state), 11) +
		pad(info, max(width-fixed, 0)) + " " +
		mined
}

// windowText says whether, and why not, the ready ships mine.
func (d *dashboard) windowText() string {
	switch d.window {
	case miningOpen:
		return "mining during the enemy's turn"
	case miningClosed:
		return "your turn: no mining"
	case miningSetup:
		return "mining starts with the battle"
	case miningOff:
		return "mining is off on this server"
	}
	return ""
}

func (d *dashboard) phaseLook(p shipPhase) (symbol, state string, style lipgloss.Style) {
	switch p {
	case shipProvisioning:
		return d.spin.View(), "deploying", d.st.warn
	case shipBooting:
		return d.spin.View(), "booting", d.st.warn
	case shipReady:
		if d.window == miningOpen {
			return "●", "mining", d.st.ok
		}
		return "●", "ready", d.st.accent
	case shipWaiting:
		return "◌", "no miner", d.st.warn
	case shipStuck:
		return "!", "stuck", d.st.bad
	case shipFailed:
		return "✗", "failed", d.st.bad
	case shipSinking:
		return "▼", "sinking", d.st.bad
	}
	return "✕", "sunk", d.st.faint
}

// hull draws the ship one cell per square, hit cells red. The connector does
// not learn which cells were hit, only how many.
func (d *dashboard) hull(s *shipRow) string {
	if s.length == 0 {
		return d.st.faint.Render("·")
	}
	if s.phase == shipSunk {
		return d.st.bad.Faint(true).Render(strings.Repeat("×", s.length))
	}
	hits := min(s.hits, s.length)
	return d.st.bad.Render(strings.Repeat("■", hits)) + d.st.accent.Render(strings.Repeat("■", s.length-hits))
}

func (d *dashboard) logBox(w, lines int) string {
	inner := w - d.st.box.GetHorizontalFrameSize()
	shown := d.logs[max(len(d.logs)-lines, 0):]
	rows := make([]string, 0, lines)
	for _, l := range shown {
		rows = append(rows, pad(d.st.faint.Render(l.at.Format("15:04:05"))+" "+l.text, inner))
	}
	for len(rows) < lines {
		rows = append(rows, pad("", inner))
	}
	return d.st.heading.Render("Log") + "\n" + d.st.box.Render(strings.Join(rows, "\n"))
}

func (d *dashboard) footer(w int) string {
	var s string
	switch {
	case d.failed:
		s = d.st.faint.Render("press any key to exit")
	case d.confirming:
		s = d.st.warn.Render("Stop the connector and " + d.cleanup + "? y/n")
	case d.stopping:
		s = d.st.warn.Render("Stopping: about to "+d.cleanup+".") + d.st.faint.Render("  ctrl+c again quits without cleaning up")
	default:
		s = d.st.faint.Render("q stop (asks first) · ctrl+c stop now")
	}
	return ansi.Truncate(s, w, "…")
}

// summaryLogLines is how much of the log the summary keeps.
const summaryLogLines = 12

// summary is printed to the terminal after the dashboard closes: the terminal
// drops the dashboard's alternate screen, so this keeps its last state, in the
// same boxes, sized to its content instead of the window.
func (d *dashboard) summary() string {
	w, _ := d.size()
	parts := []string{d.header(w), "", d.shipsBox(w, math.MaxInt)}
	if n := min(len(d.logs), summaryLogLines); n > 0 {
		parts = append(parts, "", d.logBox(w, n))
	}
	return lipgloss.JoinVertical(lipgloss.Left, parts...)
}

// displayName turns a ship's resource name ("faf-<game>-<slot>-patrol-boat")
// into its name in the game, for backends that do not send the label.
func displayName(name string) string {
	parts := strings.SplitN(name, "-", 4)
	if len(parts) != 4 || parts[0] != "faf" {
		return name
	}
	words := strings.Split(parts[3], "-")
	for i, w := range words {
		if w != "" {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}

// pad truncates or fills s, which may be styled, to exactly width cells.
func pad(s string, width int) string {
	s = ansi.Truncate(s, width, "…")
	return s + strings.Repeat(" ", max(width-lipgloss.Width(s), 0))
}

type styles struct {
	title, heading, bold, faint, accent, ok, warn, bad, box lipgloss.Style
}

func newStyles(isDark bool) styles {
	ld := lipgloss.LightDark(isDark)
	accent := ld(lipgloss.Color("#0969da"), lipgloss.Color("#58a6ff"))
	faint := ld(lipgloss.Color("#6e7781"), lipgloss.Color("#8b949e"))
	return styles{
		title:   lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#ffffff")).Background(ld(lipgloss.Color("#cf222e"), lipgloss.Color("#da3633"))).Padding(0, 1),
		heading: lipgloss.NewStyle().Bold(true),
		bold:    lipgloss.NewStyle().Bold(true),
		faint:   lipgloss.NewStyle().Foreground(faint),
		accent:  lipgloss.NewStyle().Foreground(accent),
		ok:      lipgloss.NewStyle().Foreground(ld(lipgloss.Color("#1a7f37"), lipgloss.Color("#3fb950"))),
		warn:    lipgloss.NewStyle().Foreground(ld(lipgloss.Color("#9a6700"), lipgloss.Color("#d29922"))),
		bad:     lipgloss.NewStyle().Foreground(ld(lipgloss.Color("#cf222e"), lipgloss.Color("#f85149"))),
		box:     lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(faint).Padding(0, 1),
	}
}

// wizardBanner heads the setup questions.
func wizardBanner() string {
	st := newStyles(lipgloss.HasDarkBackground(os.Stdin, os.Stdout))
	return "\n" + st.title.Render("FIRE & FORGET") + st.faint.Render("  connector "+version) + "\n"
}

// lineWriter turns writes (log lines, tool output) into whole lines for the
// dashboard. Tools may redraw a line with \r; each version becomes a line.
type lineWriter struct {
	mu   sync.Mutex
	buf  []byte
	send func(line string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexAny(w.buf, "\r\n")
		if i < 0 {
			break
		}
		line := strings.TrimSpace(ansi.Strip(string(w.buf[:i])))
		w.buf = w.buf[i+1:]
		if line != "" {
			w.send(line)
		}
	}
	return len(p), nil
}
