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
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"charm.land/log/v2"
	"github.com/charmbracelet/colorprofile"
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

	conn  connEvent
	phase string
	ships map[string]*shipRow
	logs  []logMsg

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
	send := func(line string) { p.Send(logMsg{time.Now(), line}) }
	log.SetOutput(&lineWriter{send: send, keepStyle: true})
	log.SetColorProfile(colorprofile.Detect(os.Stdout, os.Environ()))
	log.SetReportTimestamp(false)
	toolOutput = &lineWriter{send: send}
	c.notify = func(e any) { p.Send(e) }

	go func() {
		err := runLocal(ctx, c, o)
		p.Send(doneMsg{err})
	}()
	_, runErr := p.Run()

	log.SetOutput(os.Stderr)
	log.SetColorProfile(colorprofile.Detect(os.Stderr, os.Environ()))
	log.SetReportTimestamp(true)
	fmt.Println(d.summary())
	switch {
	case runErr != nil:
		return runErr
	case d.forced:
		return errors.New("quit without cleaning up: run the connector again with the same token and stop it to remove the fleet")
	}
	return d.err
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
	case phaseEvent:
		d.phase = msg.text
	case shipEvent:
		d.updateShip(msg)
	case damageEvent:
		if s := d.ships[msg.id]; s != nil {
			s.hits = msg.hits
		}
	case minedEvent:
		if s := d.ships[msg.id]; s != nil {
			s.mined++
		}
	case fleetClearedEvent:
		clear(d.ships)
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

func (d *dashboard) render() string {
	w, h := d.size()
	parts := []string{d.header(w)}
	switch {
	case d.failed:
		parts = append(parts, d.st.bad.Width(w).Render("✗ "+d.err.Error()))
	case d.phase != "":
		parts = append(parts, d.spin.View()+" "+d.st.warn.Render(d.phase))
	}
	parts = append(parts, "", d.shipsBox(w))
	footer := d.footer(w)
	used := 0
	for _, p := range parts {
		used += lipgloss.Height(p)
	}
	// What is left goes to the log: its heading, its borders and the footer.
	logLines := max(h-used-lipgloss.Height(footer)-4, 3)
	parts = append(parts, "", d.logBox(w, logLines), footer)
	return lipgloss.JoinVertical(lipgloss.Left, parts...)
}

func (d *dashboard) header(w int) string {
	title := d.st.title.Render("FIRE and FORGET") + d.st.faint.Render("  connector "+version)
	status := d.connBadge()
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
		return d.st.faint.Render("■ ended")
	}
	return d.st.warn.Render("◌ connecting")
}

func (d *dashboard) shipsBox(w int) string {
	inner := w - d.st.box.GetHorizontalFrameSize()
	rows := d.sortedShips()
	mining, mined := 0, 0
	for _, s := range rows {
		mined += s.mined
		if s.phase == shipMining {
			mining++
		}
	}
	heading := d.st.heading.Render("Ships")
	if len(rows) > 0 {
		heading += d.st.faint.Render(fmt.Sprintf("  %d/%d mining · %d solved", mining, len(rows), mined))
	}
	lines := make([]string, 0, len(rows))
	for _, s := range rows {
		lines = append(lines, d.shipLine(s, inner))
	}
	if len(lines) == 0 {
		lines = append(lines, pad(d.st.faint.Render("No active ships: waiting for a fleet to be deployed."), inner))
	}
	return heading + "\n" + d.st.box.Render(strings.Join(lines, "\n"))
}

// shipLine is one ship: state, name, hull with its hits, what it runs in and
// how many challenges it solved.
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
	info := d.st.faint.Render(s.target)
	switch {
	case s.detail == "" || s.phase == shipMining || s.phase == shipSunk:
	case s.phase == shipFailed || stuck(s.detail):
		info = d.st.bad.Render(s.detail)
	case s.phase == shipWaiting || s.phase == shipBooting:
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

func (d *dashboard) phaseLook(p shipPhase) (symbol, state string, style lipgloss.Style) {
	switch p {
	case shipProvisioning:
		return d.spin.View(), "deploying", d.st.warn
	case shipBooting:
		return d.spin.View(), "booting", d.st.warn
	case shipMining:
		return "●", "mining", d.st.ok
	case shipWaiting:
		return "◌", "no miner", d.st.warn
	case shipFailed:
		return "✗", "failed", d.st.bad
	case shipSinking:
		return "▼", "sinking", d.st.bad
	}
	return "✕", "sunk", d.st.faint
}

// stuck is true for pod problems that do not fix themselves by waiting.
func stuck(detail string) bool {
	for _, reason := range []string{"ImagePullBackOff", "ErrImagePull", "CrashLoopBackOff", "CreateContainerConfigError", "InvalidImageName", "not scheduled"} {
		if strings.HasPrefix(detail, reason) {
			return true
		}
	}
	return false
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

// summary is printed to the terminal after the dashboard closes, so the
// fleet's last state and log stay visible.
func (d *dashboard) summary() string {
	w, _ := d.size()
	var b strings.Builder
	b.WriteString(d.st.faint.Render(ansi.Truncate(d.where, w, "…")) + "\n")
	for _, s := range d.sortedShips() {
		b.WriteString(d.shipLine(s, w) + "\n")
	}
	for _, l := range d.logs[max(len(d.logs)-12, 0):] {
		b.WriteString(ansi.Truncate(d.st.faint.Render(l.at.Format("15:04:05"))+" "+l.text, w, "…") + "\n")
	}
	return b.String()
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
	return "\n" + st.title.Render("FIRE and FORGET") + st.faint.Render("  connector "+version) + "\n"
}

// lineWriter turns writes (log lines, tool output) into whole lines for the
// dashboard. Tools may redraw a line with \r; each version becomes a line.
// Escape sequences are stripped unless keepStyle is set (the logger's colours).
type lineWriter struct {
	mu        sync.Mutex
	buf       []byte
	send      func(line string)
	keepStyle bool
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
		line := string(w.buf[:i])
		if !w.keepStyle {
			line = ansi.Strip(line)
		}
		line = strings.TrimSpace(line)
		w.buf = w.buf[i+1:]
		if line != "" {
			w.send(line)
		}
	}
	return len(p), nil
}
