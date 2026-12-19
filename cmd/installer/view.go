package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

const (
	BgBase       lipgloss.Color = "#0D0F12"
	BgElevated   lipgloss.Color = "#14171C"
	Primary      lipgloss.Color = "#F97316"
	Secondary    lipgloss.Color = "#FFD21F"
	FgPrimary    lipgloss.Color = "#F5F7FA"
	FgSecondary  lipgloss.Color = "#A6B1C2"
	FgMuted      lipgloss.Color = "#7C8798"
	SuccessColor lipgloss.Color = "#10B981"
	ErrorColor   lipgloss.Color = "#EF4444"
)

func fg(c lipgloss.Color) lipgloss.Style { return lipgloss.NewStyle().Foreground(c).Background(BgBase) }

func ensureTrueColorHint() {
	if os.Getenv("COLORTERM") != "" {
		return
	}
	for _, hint := range []string{"256color", "truecolor", "xterm", "screen", "tmux", "kitty", "foot", "alacritty"} {
		if strings.Contains(strings.ToLower(os.Getenv("TERM")), hint) {
			_ = os.Setenv("COLORTERM", "truecolor")
			return
		}
	}
}

const banner = `███  ██ ██████ █████▄      ██             ██
████ ██    ██  ██  ██  ▄▄▄▄██ ██  ██ ▄███ ██ ██
██ ████  ██    █████▄ ██   ██ ██  ██ ██   ████
██  ███ ██████ █████▀  ▀▀▀▀██ ▀████▀ ▀███ ██ ██`

func BeamsTextEffect(frame int) string {
	var b strings.Builder
	for row, line := range strings.Split(banner, "\n") {
		if row > 0 {
			b.WriteByte('\n')
		}
		for col, ch := range []rune(fmt.Sprintf("%-47s", line)) {
			c := Primary
			if col < 21 {
				c = Secondary
			}
			d := frame%100 - col - row*2
			if d >= 0 && d < 3 {
				c = FgPrimary
			}
			b.WriteString(fg(c).Render(string(ch)))
		}
	}
	return b.String()
}

func TypewriterTicker(frame int) string {
	lines := []string{"Sonarr called. It wants its episodes in order.", "Some assembly required. PAR2 brought the spare parts.", "A duck walks into a SAB API and asks for the bill."}
	s := lines[(frame/105)%len(lines)]
	return s[:min(len(s), frame%105+1)]
}

func (m *model) summary() string {
	var b strings.Builder
	fmt.Fprintln(&b, m.action)
	if m.action == uninstall {
		fmt.Fprintf(&b, "Disable service and remove both binaries and the unit.\n%s\n%s\nKeep manual drop-ins and all download, completion, staging and media roots.", m.original, removalOptions[m.removal])
		return b.String()
	}
	if len(m.packages) > 0 {
		fmt.Fprintf(&b, "%s: %s\n", m.pm, strings.Join(m.packages, " "))
	}
	if !m.managed {
		if m.clone {
			fmt.Fprintln(&b, "Clone Nomadcxx/NZBduck (main)")
		}
		if m.web {
			fmt.Fprintln(&b, "Build web UI with npm ci and npm run build")
		}
		fmt.Fprintln(&b, "Build and replace /usr/bin/nzbduck and nzbduck-installer")
	}
	if m.action == update {
		fmt.Fprint(&b, "Keep state and overrides. Restart only if active.")
		return b.String()
	}
	fmt.Fprintf(&b, "Account nzbduck:nzbduck   State (0700) %s\n", m.paths[0])
	for i, path := range m.paths {
		if i > 0 && path != "" {
			fmt.Fprintf(&b, "Create or bind empty %s: %s\n", fields[i], path)
		}
	}
	if m.sab != "" {
		fmt.Fprintf(&b, "Import settings from %s (append providers and import categories)\n", m.sab)
	}
	if !m.configured {
		fmt.Fprintln(&b, "First listen", m.listen)
	}
	if m.system {
		fmt.Fprintf(&b, "Enable, restart and verify nzbduck.service\n%s\n%s", overridePath, m.override())
	} else {
		fmt.Fprint(&b, "Skip unit setup. Restart any previously active service.")
	}
	return strings.TrimSpace(b.String())
}

var removalOptions = []string{"Keep config.toml and queue.db (recommended)", "Keep config.toml, remove queue.db", "Remove the entire NZBduck state directory"}

func (m *model) screen() (title, body, help string) {
	help = "↑/↓ select    Enter continue    Esc back    Ctrl+C quit"
	var lines []string
	switch m.step {
	case stepWelcome:
		title = "NZBduck   /   Linux installer"
		lines = append(lines, "Choose an action for this host.", "")
		if m.managed {
			lines = append(lines, "Package managed. Use your package manager to update or remove.")
		}
		if m.existing && !m.managed {
			lines = append(lines, "Update keeps state and overrides. Install opens full setup.", "")
		}
		help = "↑/↓ select    Enter continue    q quit"
	case stepDependencies:
		title = "Dependencies   /   " + m.distro + "   " + m.pm
		lines = append(lines, "Runtime    bwrap · ionice · nice · runuser", "Optional   par2 · unrar · 7z")
		if !m.managed {
			build := "Build      Go 1.26+ · gcc · g++"
			if m.web {
				build += " · Node · npm"
			}
			lines = append(lines, build)
		}
		if len(m.required) > 0 {
			lines = append(lines, "Required: "+strings.Join(m.required, ", "))
		}
		if len(m.optional) > 0 {
			lines = append(lines, "Recommended: "+strings.Join(m.optional, ", "))
		}
		if len(m.options()) == 0 {
			lines = append(lines, "Install missing tools manually, then return to this page.")
		}
		lines = append(lines, "")
	case stepStorageRoots:
		title = "Storage   /   Empty directories only"
		lines = append(lines, "Leave new roots blank to defer. Use a private stage only across disks.", "Choose trusted paths such as /srv/nzbduck/work and /srv/nzbduck/tv.")
		help = "Tab/↑/↓ field    Enter continue    Esc back    Ctrl+C quit"
	case stepSystemService:
		title = "Service   /   nzbduck:nzbduck"
		lines = append(lines, "Use an existing group for shared completion directories.", "Set a password before enabling LAN access in the web UI.", "Optional SABnzbd (.ini) or NZBGet (.conf) import as nzbduck. Paths stay unchanged.", "")
		help = "Tab/↑/↓ field    Space toggle    Enter review    Esc back"
	case stepUninstallConfirm:
		title = "Uninstall   /   " + m.original
		lines = append(lines, "Bound download, completion, staging and media roots are never deleted.", "Removing the database loses jobs and binding records.", "")
	case stepConfirm:
		title = "Confirm changes"
		lines = append(lines, m.summary())
		help = "↑/↓ scroll    Enter apply    Esc back    Ctrl+C quit"
	case stepInstalling:
		title = m.action
		for _, t := range m.tasks {
			status := fg(SuccessColor).Render("[OK]")
			if t.status == "SKIP" {
				status = fg(FgMuted).Render("[SKIP]")
			}
			if t.status == "" {
				status = fg(Secondary).Render(string([]rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")[m.frame%10]))
			}
			lines = append(lines, status+fg(FgPrimary).Render("  "+t.name))
		}
		help = "Please wait while the installer finishes."
	case stepComplete:
		title = "Complete"
		if m.taskFailure != nil {
			title = "[FAIL] " + m.action
			lines = append(lines, m.taskFailure.Error())
		} else if m.action == uninstall {
			lines = append(lines, "NZBduck removed. Media and download directories are untouched.")
		} else {
			if !m.system && m.action != update {
				lines = append(lines, "Start manually: sudo -u nzbduck nzbduck -state "+m.paths[0]+" serve")
			} else {
				lines = append(lines, "systemctl status nzbduck")
			}
			if m.configured || m.action == update {
				lines = append(lines, "Open your configured web address.")
			} else {
				lines = append(lines, "Open http://"+m.listen+" to set the admin password and copy API keys.")
			}
			lines = append(lines, "sudo -u nzbduck nzbduck -state "+m.paths[0]+" disk")
		}
		if m.log != nil {
			lines = append(lines, "", "Log: "+m.log.Name())
		}
		help = "↑/↓ scroll    Enter exit"
	}
	for i, opt := range m.options() {
		prefix := "  "
		c := FgPrimary
		if i == m.row {
			prefix = "▸ "
			c = Secondary
		}
		if m.field() >= 0 {
			j := i
			if m.step == stepSystemService {
				j += groupIndex
			}
			value := ""
			switch {
			case j == systemIndex:
				value = map[bool]string{true: "[x]", false: "[ ]"}[m.system]
			case j == listenIndex && m.configured:
				value = "Keep config.toml"
			case j == 0 && m.previous:
				value = m.original + " (existing)"
			default:
				value = m.inputs[j].View()
			}
			lines = append(lines, fg(c).Render(fmt.Sprintf("%s%-17s", prefix, opt))+value)
		} else {
			lines = append(lines, fg(c).Render(prefix+opt))
		}
	}
	if m.validation != nil {
		lines = append(lines, fg(ErrorColor).Render(ansi.Truncate(m.validation.Error(), m.innerWidth(), "…")))
	}
	return title, ansi.Hardwrap(strings.Join(lines, "\n"), m.innerWidth(), true), help
}

func (m *model) innerWidth() int { return min(94, m.width-10) }
func (m *model) maxScroll() int {
	_, body, _ := m.screen()
	return max(0, lipgloss.Height(body)-(m.height-11))
}

func (m *model) View() string {
	if m.width <= 0 || m.height <= 0 {
		return ""
	}
	if m.width < 80 || m.height < 24 {
		return fg(ErrorColor).Width(m.width).Height(m.height).MaxHeight(m.height).Render("Terminal too small. Minimum 80x24.")
	}
	title, body, help := m.screen()
	rows := strings.Split(body, "\n")
	capacity := m.height - 11
	start := min(m.scroll, max(0, len(rows)-capacity))
	if len(rows) > capacity {
		title += fmt.Sprintf("   %d–%d/%d", start+1, start+capacity, len(rows))
	}
	color := Primary
	if m.taskFailure != nil {
		color = ErrorColor
	}
	box := fg(FgPrimary).Border(lipgloss.RoundedBorder()).BorderForeground(Primary).BorderBackground(BgBase).Padding(0, 2).Width(m.innerWidth() + 4).Height(capacity + 1)
	panel := box.Render(fg(color).Bold(true).Render(ansi.Truncate(title, m.innerWidth(), "…")) + "\n" + strings.Join(rows[start:min(len(rows), start+capacity)], "\n"))
	center := func(s string) string {
		return lipgloss.PlaceHorizontal(m.width, lipgloss.Center, s, lipgloss.WithWhitespaceBackground(BgBase))
	}
	content := center(BeamsTextEffect(m.frame)) + "\n" + center(fg(FgSecondary).Render(TypewriterTicker(m.frame))) + "\n" + center(panel) + "\n" + center(fg(FgSecondary).Render(help))
	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, content, lipgloss.WithWhitespaceBackground(BgBase))
}
