package main

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

func TestScreens(t *testing.T) {
	m := wizard(t, true, false)
	m.action = install
	m.tasks = []progress{{status: "OK", name: "checked"}, {status: "SKIP", name: "web"}}
	for step := stepWelcome; step <= stepComplete; step++ {
		m.move(step)
		view := m.View()
		if lipgloss.Height(view) != 24 || lipgloss.Width(view) != 80 || !strings.Contains(view, "╭") {
			t.Fatalf("%d %dx%d\n%s", step, lipgloss.Width(view), lipgloss.Height(view), ansi.Strip(view))
		}
	}
	m.move(stepConfirm)
	m.system = true
	for i := range m.paths {
		m.paths[i] = "/" + strings.Repeat("z", 100)
	}
	if m.maxScroll() == 0 {
		t.Fatal("missing scroll")
	}
	press(m, tea.KeyPgDown)
	if m.scroll == 0 {
		t.Fatal("scroll failed")
	}
	for _, size := range []tea.WindowSizeMsg{{Width: 79, Height: 24}, {Width: 80, Height: 23}} {
		m.Update(size)
		press(m, tea.KeyEnter)
		if !strings.Contains(m.View(), "80x24") || m.step != stepConfirm {
			t.Fatal(m.View())
		}
	}
}
