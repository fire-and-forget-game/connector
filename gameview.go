package main

// Drawing the game screen of gameui.go.

import (
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// boardWidth: row labels plus ten cells of two columns.
const boardWidth = 3 + boardSize*2

func (u *gameUI) View() tea.View {
	v := tea.NewView(u.render())
	v.AltScreen = true
	v.WindowTitle = "Fire & Forget"
	return v
}

func (u *gameUI) size() (int, int) {
	w, h := u.width, u.height
	if w <= 0 {
		w = 100
	}
	if h <= 0 {
		h = 32
	}
	return w, h
}

func (u *gameUI) render() string {
	w, h := u.size()
	if u.game == nil {
		status := u.spin.View() + " Joining the game…"
		if u.leaving {
			status = u.spin.View() + " Leaving…"
		}
		return u.header(w) + "\n\n" + status
	}
	parts := []string{u.header(w)}
	switch u.game.Phase {
	case "lobby":
		parts = append(parts, u.lobbyView())
	case "setup":
		parts = append(parts, u.setupView())
	default:
		parts = append(parts, u.battleView())
	}
	if line := u.flashLine(w); line != "" {
		parts = append(parts, line)
	}
	if fleet := u.fleetPanel(w); fleet != "" {
		parts = append(parts, fleet)
	}
	footer := u.footer(w)
	used := 0
	for _, p := range parts {
		used += lipgloss.Height(p) + 1
	}
	if rows := h - used - lipgloss.Height(footer) - 1; rows >= 2 {
		parts = append(parts, u.logView(w, rows))
	}
	parts = append(parts, footer)
	// Whatever a part holds, no line may wrap the terminal.
	lines := strings.Split(lipgloss.JoinVertical(lipgloss.Left, parts...), "\n")
	for i, l := range lines {
		lines[i] = ansi.Truncate(l, w, "…")
	}
	return strings.Join(lines, "\n")
}

func (u *gameUI) header(w int) string {
	left := u.st.title.Render("FIRE & FORGET")
	right := ""
	if g := u.game; g != nil {
		vs := g.Me.Name + " vs " + "…"
		if g.Opponent != nil {
			vs = g.Me.Name + " vs " + g.Opponent.Name
		}
		left += u.st.faint.Render("  game ") + u.st.bold.Render(g.ID) + u.st.faint.Render(" · "+vs)
		right = u.st.warn.Render(tokens(g.Me.Tokens)+" ⛁") + u.st.faint.Render(fmt.Sprintf("  bank %s", tokens(g.Me.Bank)))
	}
	if !u.online {
		right = u.st.warn.Render("↻ reconnecting  ") + right
	}
	gap := max(w-lipgloss.Width(left)-lipgloss.Width(right), 1)
	return ansi.Truncate(left+strings.Repeat(" ", gap)+right, w, "…") + "\n"
}

func (u *gameUI) lobbyView() string {
	return strings.Join([]string{
		u.st.bold.Render("Waiting for an opponent."),
		"",
		"Share the game code  " + u.st.title.Render(u.game.ID) + u.st.faint.Render("  (c copies it)"),
		u.st.faint.Render("They join with `faf-connector play`, or in the browser at " + u.base + "."),
	}, "\n")
}

// ---------------------------------------------------------------------------
// Setup

func (u *gameUI) setupView() string {
	w, _ := u.size()
	g := u.game
	fleet := u.cfg.fleetFor(g.FleetSize)
	var board string
	if g.Me.Deployed {
		board = u.drawBoard("Your fleet", u.ownLook(), nil, 0)
	} else {
		board = u.drawBoard("Place your fleet", u.placementLook(fleet), nil, 0)
	}

	var side []string
	if g.Me.Deployed {
		side = append(side, u.st.heading.Render("Your ships"))
		side = append(side, u.ownShips(w-boardWidth-4)...)
		opp := "still preparing"
		if g.Opponent == nil {
			opp = "not there"
		} else if g.Opponent.Deployed {
			opp = "deploying its fleet"
		}
		side = append(side, "", u.st.faint.Render("Opponent: "+opp+"."),
			u.st.faint.Render("The battle starts when all ships of both fleets are online."))
	} else {
		side = append(side, u.st.heading.Render("Ships"))
		for slot, s := range fleet {
			mark := "  "
			if slot == u.active {
				mark = u.st.accent.Render("▸ ")
			}
			done := ""
			if slices.ContainsFunc(u.placed, func(p placement) bool { return p.Slot == slot }) {
				done = u.st.ok.Render(" ✓")
			}
			side = append(side, fmt.Sprintf("%s%d %s %s%s", mark, slot+1, pad(s.Name, 12), u.st.accent.Render(strings.Repeat("■", s.Length)), done))
		}
		orientation := "horizontal"
		if u.vertical {
			orientation = "vertical"
		}
		side = append(side, "", u.st.faint.Render("Orientation: "+orientation))
		if completeFleet(fleet, u.placed) {
			side = append(side, u.st.ok.Render("Fleet placed. Press d to deploy it."))
		} else {
			side = append(side, u.st.faint.Render("Place every ship, then press d to deploy."))
		}
	}
	side = append(side, "", u.armory())
	return lipgloss.JoinHorizontal(lipgloss.Top, column(board, boardWidth+4), strings.Join(side, "\n"))
}

func (u *gameUI) armory() string {
	g := u.game
	lines := []string{u.st.heading.Render("Armory") + u.st.faint.Render(fmt.Sprintf("  bank %s; prepaid charges, one per kind", tokens(g.Me.Bank)))}
	for _, kind := range powerupKinds {
		price := u.cfg.powerupCost(kind, g.FleetSize) * chargeMult
		state := u.st.faint.Render(fmt.Sprintf("%d from the bank", price))
		if slices.Contains(g.Me.Charges, kind) {
			state = u.st.ok.Render("ready ✓")
		}
		lines = append(lines, fmt.Sprintf("  %s %s", pad(u.cfg.Powerups[kind].Label, 12), state))
	}
	if u.buying {
		lines = append(lines, u.st.warn.Render("Buy which? s sonar · r recon · a airstrike"))
	}
	return strings.Join(lines, "\n")
}

// ---------------------------------------------------------------------------
// Battle

func (u *gameUI) battleView() string {
	w, _ := u.size()
	g := u.game
	radius := 0
	if u.power == "sonar" || u.power == "airstrike" {
		radius = 1
	}
	var cursor *coord
	if g.myTurn() {
		cursor = &u.cursor
	}
	enemy := u.drawBoard("Enemy waters", u.enemyLook(), cursor, radius) + "\n\n" + strings.Join(u.enemyShips(), "\n")
	own := u.drawBoard("Your fleet", u.ownLook(), nil, 0) + "\n\n" + strings.Join(u.ownShips(w-36), "\n")
	boards := lipgloss.JoinHorizontal(lipgloss.Top, column(enemy, 36), own)
	return strings.Join([]string{u.banner(), "", boards, "", u.powerBar()}, "\n")
}

func (u *gameUI) banner() string {
	g := u.game
	if g.Phase == "finished" {
		text := u.st.faint.Render("Game over")
		switch {
		case g.Winner == g.Me.ID:
			text = u.st.ok.Bold(true).Render("You win!")
		case g.Winner != "":
			text = u.st.bad.Bold(true).Render("You lost.")
		}
		if g.Me.Banked != nil {
			text += u.st.faint.Render(fmt.Sprintf("  %s tokens banked for future games (now %s).", tokens(*g.Me.Banked), tokens(g.Me.Bank)))
		}
		return text
	}
	opponent := "The opponent"
	if g.Opponent != nil {
		opponent = g.Opponent.Name
	}
	status := u.st.faint.Render(opponent + "'s turn…")
	if g.myTurn() {
		status = u.st.ok.Bold(true).Render("Your turn: fire!")
	}
	if g.TurnDeadline == 0 {
		return status
	}
	left := max(time.UnixMilli(g.TurnDeadline).Sub(u.now), 0)
	secs := int((left + time.Second - 1) / time.Second)
	total := max(g.TurnSeconds, 1)
	filled := min(secs*20/total, 20)
	style := u.st.ok
	if secs <= 5 {
		style = u.st.bad
	}
	return status + "  " + style.Render(strings.Repeat("━", filled)) + u.st.faint.Render(strings.Repeat("━", 20-filled)) + style.Render(fmt.Sprintf(" %2ds", secs))
}

func (u *gameUI) powerBar() string {
	g := u.game
	if g.Phase == "finished" {
		return ""
	}
	keys := map[string]string{"sonar": "s", "recon": "r", "airstrike": "a"}
	var items []string
	for _, kind := range powerupKinds {
		def := u.cfg.Powerups[kind]
		price := fmt.Sprintf("%d⛁", u.cfg.powerupCost(kind, g.FleetSize))
		if slices.Contains(g.Me.Charges, kind) {
			price = "prepaid"
		}
		item := fmt.Sprintf("%s %s %s", keys[kind], def.Label, price)
		switch {
		case u.power == kind:
			item = u.st.title.Render(item)
		case u.powerReady(kind) != "":
			item = u.st.faint.Render(item)
		default:
			item = u.st.warn.Render(item)
		}
		items = append(items, item)
	}
	line := strings.Join(items, "   ")
	if u.power != "" {
		line += "\n" + u.st.faint.Render(u.cfg.Powerups[u.power].Description+" Move to the target and press enter; esc cancels.")
	} else if g.myTurn() && g.PowerupUsed {
		line += "\n" + u.st.faint.Render("Power-up used this turn; now fire.")
	}
	return line
}

// ---------------------------------------------------------------------------
// Boards

type cellLook func(c coord) (string, lipgloss.Style)

// drawBoard draws a 10x10 board. cursor (if any) is highlighted, with the
// cells around it within radius for an area power-up.
func (u *gameUI) drawBoard(title string, look cellLook, cursor *coord, radius int) string {
	var b strings.Builder
	b.WriteString(u.st.heading.Render(title) + "\n   ")
	for x := range boardSize {
		b.WriteString(u.st.faint.Render(string(rune('A'+x))) + " ")
	}
	for y := range boardSize {
		b.WriteString("\n" + u.st.faint.Render(fmt.Sprintf("%2d ", y+1)))
		for x := range boardSize {
			glyph, style := look(coord{x, y})
			if cursor != nil {
				dx, dy := abs(x-cursor.X), abs(y-cursor.Y)
				switch {
				case dx == 0 && dy == 0:
					style = style.Reverse(true)
				case dx <= radius && dy <= radius:
					style = style.Background(u.st.area)
				}
			}
			b.WriteString(style.Render(glyph) + " ")
		}
	}
	return b.String()
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func (u *gameUI) water() (string, lipgloss.Style) { return "·", u.st.faint }

func (u *gameUI) placementLook(fleet []fleetSlot) cellLook {
	others := u.othersThanActive()
	placed := map[coord]bool{}
	for _, p := range others {
		for _, c := range placementCells(p, fleet[p.Slot].Length) {
			placed[c] = true
		}
	}
	preview := map[coord]bool{}
	p := u.activePlacement()
	for _, c := range placementCells(p, fleet[p.Slot].Length) {
		preview[c] = true
	}
	previewStyle := u.st.ok.Reverse(true)
	if !fits(fleet, others, p) {
		previewStyle = u.st.bad.Reverse(true)
	}
	return func(c coord) (string, lipgloss.Style) {
		switch {
		case preview[c]:
			return "■", previewStyle
		case placed[c]:
			return "■", u.st.accent
		}
		return u.water()
	}
}

func (u *gameUI) ownLook() cellLook {
	g := u.game
	ships := map[coord]shipView{}
	for _, s := range g.Me.Ships {
		for _, c := range s.Cells {
			ships[c] = s
		}
	}
	shots := map[coord]string{}
	for _, s := range g.ShotsReceived {
		shots[coord{s.X, s.Y}] = s.Result
	}
	return func(c coord) (string, lipgloss.Style) {
		s, ship := ships[c]
		switch {
		case ship && shots[c] != "":
			return "✕", u.st.bad.Bold(true)
		case ship && s.Sunk:
			return "■", u.st.bad.Faint(true)
		case ship:
			return "■", u.st.accent
		case shots[c] != "":
			return "○", u.st.faint
		}
		return u.water()
	}
}

func (u *gameUI) enemyLook() cellLook {
	g := u.game
	sunk := map[coord]bool{}
	if g.Opponent != nil {
		for _, s := range g.Opponent.Ships {
			for _, c := range s.Cells {
				sunk[c] = s.Sunk || g.Phase == "finished"
			}
		}
	}
	shots := map[coord]string{}
	for _, s := range g.ShotsFired {
		shots[coord{s.X, s.Y}] = s.Result
	}
	recon := map[coord]bool{}
	sonar := map[coord]int{}
	for _, i := range g.Intel {
		if i.Kind == "recon" {
			recon[coord{i.X, i.Y}] = true
		} else {
			sonar[coord{i.X, i.Y}] = i.Count
		}
	}
	return func(c coord) (string, lipgloss.Style) {
		count, pinged := sonar[c]
		revealed, isShip := sunk[c]
		switch {
		case isShip && revealed && shots[c] == "":
			// A ship the game revealed after it ended.
			return "■", u.st.faint
		case isShip && revealed:
			return "■", u.st.bad
		case shots[c] == "hit" || shots[c] == "sunk":
			return "✕", u.st.bad.Bold(true)
		case shots[c] == "miss":
			return "○", u.st.faint
		case recon[c]:
			return "◆", u.st.warn
		case pinged:
			return fmt.Sprint(count), u.st.warn.Bold(true)
		}
		return u.water()
	}
}

// ---------------------------------------------------------------------------
// Fleets

func (u *gameUI) hullOf(s shipView) string {
	hits := min(s.Hits, s.Length)
	if s.Sunk {
		return u.st.bad.Faint(true).Render(strings.Repeat("×", s.Length)) + strings.Repeat(" ", 6-s.Length)
	}
	return u.st.bad.Render(strings.Repeat("■", hits)) + u.st.accent.Render(strings.Repeat("■", s.Length-hits)) + strings.Repeat(" ", max(6-s.Length, 0))
}

// ownShips lists the player's ships, each within width cells.
func (u *gameUI) ownShips(width int) []string {
	var lines []string
	for _, s := range u.game.Me.Ships {
		state, style := s.State, u.st.faint
		switch s.State {
		case "online":
			state, style = "mining", u.st.ok
		case "provisioning", "booting":
			style = u.st.warn
		case "offline", "error":
			style = u.st.bad
		}
		line := u.hullOf(s) + pad(u.st.bold.Render(s.Name), 12) + pad(style.Render(state), 14) + u.st.faint.Render(tokens(s.TokensMined)+"⛁")
		problem := u.shipProblems[s.Slot]
		if problem == "" {
			problem = s.Error
		}
		if problem != "" && s.State != "online" && !s.Sunk {
			problemStyle := u.st.warn
			if stuck(problem) || s.State == "error" {
				problemStyle = u.st.bad
			}
			line += "\n" + strings.Repeat(" ", 6) + problemStyle.Render(ansi.Truncate(problem, max(width-6, 10), "…"))
		}
		lines = append(lines, line)
	}
	return lines
}

func (u *gameUI) enemyShips() []string {
	g := u.game
	if g.Opponent == nil {
		return nil
	}
	var lines []string
	for _, s := range g.Opponent.Ships {
		state := u.st.faint.Render("afloat")
		if s.Sunk {
			state = u.st.bad.Render("sunk")
		}
		lines = append(lines, u.hullOf(s)+pad(u.st.bold.Render(s.Name), 12)+state)
	}
	return lines
}

// ---------------------------------------------------------------------------
// The fleet's connector, the log and the footer

func (u *gameUI) fleetPanel(w int) string {
	g := u.game
	if g.Me.Infra == nil || g.Me.Infra.DockToken == "" {
		return ""
	}
	if u.external {
		// The code goes in at the connector's prompt, not as --token, so it stays
		// out of the process list (main.go).
		cmd := "faf-connector --server " + g.Server.TunnelURL
		docked := u.st.warn.Render("not docked yet")
		for _, d := range g.Me.Infra.Docks {
			if d.Connected {
				docked = u.st.ok.Render("● docked: " + d.ID + " on " + d.Hostname)
			}
		}
		return u.st.heading.Render("Your fleet's connector  ") + docked + "\n" + u.st.faint.Render("Run it where the fleet should run: ") + ansi.Truncate(cmd, w-34, "…") +
			"\n" + u.st.faint.Render("and enter the pairing code: ") + u.st.bold.Render(g.Me.Infra.DockToken)
	}
	var status string
	switch {
	case u.fleetDone && u.fleetErr != nil:
		status = u.st.bad.Render("✗ " + u.fleetErr.Error())
	case u.fleetDone:
		status = u.st.faint.Render("■ fleet removed")
	case u.fleetPhase != "":
		status = u.spin.View() + " " + u.st.warn.Render(u.fleetPhase)
	case u.fleetConn.state == connConnected:
		status = u.st.ok.Render("● docked")
	case u.fleetConn.state == connRetrying:
		status = u.st.warn.Render("↻ reconnecting: " + u.fleetConn.detail)
	default:
		status = u.spin.View() + " " + u.st.warn.Render("starting")
	}
	lines := []string{ansi.Truncate(u.st.heading.Render("Fleet  ")+status, w, "…")}
	for _, l := range u.fleetLog[max(len(u.fleetLog)-2, 0):] {
		lines = append(lines, ansi.Truncate(u.st.faint.Render(l.at.Format("15:04:05")+" "+l.text), w, "…"))
	}
	return strings.Join(lines, "\n")
}

func (u *gameUI) logView(w, rows int) string {
	entries := u.game.Log
	entries = entries[max(len(entries)-rows+1, 0):]
	lines := []string{u.st.heading.Render("Log")}
	for _, e := range entries {
		style := u.st.faint
		switch e.Tone {
		case "hit", "sunk":
			style = u.st.bad
		case "infra":
			style = u.st.accent
		case "power":
			style = u.st.warn
		case "win":
			style = u.st.ok.Bold(true)
		case "info":
			style = lipgloss.NewStyle()
		}
		at := time.UnixMilli(e.TS).Format("15:04:05")
		lines = append(lines, ansi.Truncate(u.st.faint.Render(at)+" "+style.Render(e.Text), w, "…"))
	}
	return strings.Join(lines, "\n")
}

func (u *gameUI) flashLine(w int) string {
	if u.flash == "" || u.now.Sub(u.flashT) > 5*time.Second {
		return ""
	}
	style := u.st.ok
	if u.bad {
		style = u.st.bad
	}
	return ansi.Truncate(style.Render(u.flash), w, "…")
}

func (u *gameUI) footer(w int) string {
	var s string
	switch {
	case u.leaving && u.fleetRunning():
		s = u.st.warn.Render("Removing your fleet before leaving…") + u.st.faint.Render("  ctrl+c again quits without cleaning up")
	case u.leaving:
		s = u.st.warn.Render("Leaving…")
	case u.confirming:
		s = u.st.warn.Render("Abandon the game? Your opponent wins, and your fleet is removed. y/n")
	case u.game == nil:
		s = u.st.faint.Render("ctrl+c leave")
	case u.game.Phase == "lobby":
		s = u.st.faint.Render("c copy code · q abandon · ctrl+c leave (resume later)")
	case u.game.Phase == "setup" && !u.game.Me.Deployed:
		s = u.st.faint.Render("←↑↓→ move · enter place · r rotate · tab/1-6 ship · R random · x clear · d deploy · b buy · q abandon")
	case u.game.Phase == "setup":
		s = u.st.faint.Render("b buy a charge · q abandon · ctrl+c leave (resume later)")
	case u.game.Phase == "battle":
		s = u.st.faint.Render("←↑↓→ aim · enter fire · s sonar · r recon · a airstrike · esc cancel · q abandon · ctrl+c leave")
	default:
		s = u.st.faint.Render("q quit")
	}
	return ansi.Truncate(s, w, "…")
}

// summary stays in the terminal after the game screen closes.
func (u *gameUI) summary() string {
	g := u.game
	if g == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(u.st.faint.Render("Game "+g.ID+": ") + u.banner() + "\n")
	for _, e := range g.Log[max(len(g.Log)-8, 0):] {
		b.WriteString(u.st.faint.Render(time.UnixMilli(e.TS).Format("15:04:05")+" ") + e.Text + "\n")
	}
	if g.Phase != "finished" {
		b.WriteString(u.st.faint.Render("The game goes on: `faf-connector play` resumes it.") + "\n")
	}
	return b.String()
}

// column pads every line of s to width cells, for side-by-side layouts.
func column(s string, width int) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = pad(l, width)
	}
	return strings.Join(lines, "\n")
}
