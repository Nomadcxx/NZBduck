package main

import (
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func wizard(t *testing.T, existing, managed bool) *model {
	state := t.TempDir() + "/state"
	p := plan{paths: [8]string{state}, original: state, managed: managed, listen: defaultListen}
	m := newModel(p, existing)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	return m
}
func press(m *model, keys ...tea.KeyType) {
	for _, k := range keys {
		m.Update(tea.KeyMsg{Type: k})
	}
}

func TestInstallFlow(t *testing.T) {
	for _, managed := range []bool{false, true} {
		m := wizard(t, managed, managed)
		if len(m.options()) != 1 {
			t.Fatal(m.options())
		}
		press(m, tea.KeyEnter)
		if m.step != stepDependencies {
			t.Fatal(m.step)
		}
		m.required = nil
		press(m, tea.KeyEnter, tea.KeyTab)
		if m.field() != 1 {
			t.Fatal(m.field())
		}
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("relative")})
		press(m, tea.KeyEnter)
		if m.step != stepStorageRoots || m.validation == nil {
			t.Fatal("bad path accepted")
		}
		press(m, tea.KeyCtrlU, tea.KeyEnter)
		if m.step != stepSystemService {
			t.Fatal(m.step, m.validation)
		}
		press(m, tea.KeyShiftTab, tea.KeySpace)
		if !m.system {
			t.Fatal("toggle failed")
		}
		press(m, tea.KeySpace, tea.KeyEnter)
		if m.step != stepConfirm || strings.Contains(m.summary(), "Build and replace") == managed {
			t.Fatal(m.summary())
		}
		press(m, tea.KeyEsc)
		if m.step != stepSystemService {
			t.Fatal(m.step)
		}
	}
}

func TestExistingFlow(t *testing.T) {
	m := wizard(t, true, false)
	press(m, tea.KeyEnter)
	m.required = nil
	press(m, tea.KeyEnter)
	if m.step != stepConfirm || m.action != update {
		t.Fatal(m.step, m.action)
	}
	press(m, tea.KeyEsc, tea.KeyEsc, tea.KeyUp, tea.KeyEnter)
	if m.step != stepUninstallConfirm || m.row != 0 {
		t.Fatal(m.step, m.row)
	}
	press(m, tea.KeyDown, tea.KeyEnter)
	if m.step != stepConfirm || m.removal != 1 {
		t.Fatal(m.step, m.removal)
	}
	press(m, tea.KeyEsc, tea.KeyEsc, tea.KeyDown, tea.KeyEnter)
	if m.action != install {
		t.Fatal(m.action)
	}
	m.move(stepInstalling)
	press(m, tea.KeyEsc, tea.KeyCtrlC)
	if m.step != stepInstalling {
		t.Fatal("escaped live task")
	}
	m.Update(progress{status: "done", err: errors.New("boom")})
	if m.taskFailure == nil || !strings.Contains(m.View(), "[FAIL]") {
		t.Fatal(m.View())
	}
}
