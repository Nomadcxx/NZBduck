package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/bubbles/cursor"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
)

type installStep int

const (
	stepWelcome installStep = iota
	stepDependencies
	stepStorageRoots
	stepSystemService
	stepConfirm
	stepUninstallConfirm
	stepInstalling
	stepComplete
)

type model struct {
	plan
	step                              installStep
	width, height, row, scroll, frame int
	inputs                            [systemIndex]textinput.Model
	existing                          bool
	distro                            string
	required, optional                []string
	log                               *os.File
	tasks                             []progress
	events                            chan progress
	taskFailure                       error
	validation                        error
}

func detect(rebuild bool) (plan, bool, error) {
	managed, err := packageManagedInstall()
	if err != nil {
		return plan{}, false, err
	}
	state := defaultState
	if data, e := os.ReadFile(stateFile); e == nil {
		state = strings.TrimSpace(string(data))
		if err := checkPath(state); err != nil {
			return plan{}, false, err
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return plan{}, false, e
	}
	config := exists(filepath.Join(state, "config.toml"))
	previous := config || exists(filepath.Join(state, "queue.db"))
	existing := previous || exists(binary) || exists(unitPath) || exists("/etc/systemd/system/"+unit)
	exe, err := os.Executable()
	if err != nil {
		return plan{}, false, err
	}
	clone := exe == binary+"-installer" || !exists("cmd/installer/main.go")
	p := plan{managed: managed, original: state, previous: previous, configured: config, system: exists("/run/systemd/system"), listen: defaultListen, clone: clone, web: !managed && (rebuild || clone || !exists("web/dist/index.html"))}
	p.paths[0] = state
	return p, existing, nil
}

func newModel(p plan, existing bool) *model {
	m := &model{plan: p, existing: existing}
	release, _ := os.ReadFile("/etc/os-release")
	m.distro, m.pm = platform(string(release))
	for i := range m.inputs {
		in := textinput.New()
		in.Prompt = ""
		in.Width = 47
		in.TextStyle = fg(FgPrimary)
		in.Cursor.Style = fg(Secondary)
		in.Cursor.TextStyle = in.TextStyle
		in.Cursor.SetMode(cursor.CursorStatic)
		m.inputs[i] = in
	}
	m.inputs[0].SetValue(p.original)
	m.inputs[listenIndex].SetValue(p.listen)
	return m
}

func (m *model) options() []string {
	switch m.step {
	case stepWelcome:
		if m.managed {
			return []string{configure}
		}
		if m.existing {
			return []string{update, install, uninstall}
		}
		return []string{install}
	case stepUninstallConfirm:
		return removalOptions
	case stepDependencies:
		var opts []string
		if len(m.required) == 0 {
			opts = append(opts, "Continue without installing packages")
		}
		if m.pm != "" {
			if len(m.required) > 0 {
				opts = append(opts, "Install required packages")
			}
			if len(m.optional) > 0 {
				opts = append(opts, "Install required and recommended packages")
			}
		}
		return opts
	case stepStorageRoots:
		return fields[:groupIndex]
	case stepSystemService:
		return fields[groupIndex:]
	}
	return nil
}

func (m *model) field() int {
	if m.step == stepStorageRoots {
		return m.row
	}
	if m.step == stepSystemService {
		return groupIndex + m.row
	}
	return -1
}

func (m *model) focus() {
	i := m.field()
	for j := range m.inputs {
		if i == j && !(j == 0 && m.previous || j == listenIndex && m.configured) {
			m.inputs[j].Focus()
		} else {
			m.inputs[j].Blur()
		}
	}
}

func (m *model) move(step installStep) {
	m.step, m.row, m.scroll = step, 0, 0
	m.focus()
	m.validate()
}

func (m *model) validate() {
	m.validation = nil
	switch m.step {
	case stepStorageRoots:
		for i := range m.paths {
			m.paths[i] = m.inputs[i].Value()
		}
		m.validation = m.validateRoots()
	case stepSystemService:
		m.group = m.inputs[groupIndex].Value()
		m.listen = m.inputs[listenIndex].Value()
		m.sab = m.inputs[sabIndex].Value()
		m.validation = m.validateService()
		if m.validation == nil {
			m.validation = m.validateRoots()
		}
	}
}

type tickMsg time.Time

func tick() tea.Cmd {
	return tea.Tick(80*time.Millisecond, func(t time.Time) tea.Msg { return tickMsg(t) })
}
func (m *model) Init() tea.Cmd { return tick() }
func (m *model) wait() tea.Msg { return <-m.events }

func (m *model) start() tea.Cmd {
	m.move(stepInstalling)
	p := m.plan
	events := make(chan progress, 32)
	m.events = events
	return func() tea.Msg {
		go func() {
			err := p.execute(func(e progress) { events <- e })
			events <- progress{status: "done", err: err}
		}()
		return <-events
	}
}

func (m *model) enter() tea.Cmd {
	if m.validation != nil {
		return nil
	}
	switch m.step {
	case stepWelcome:
		m.action = m.options()[m.row]
		if m.action == uninstall {
			m.move(stepUninstallConfirm)
			break
		}
		m.required, m.optional = missing(m.pm, !m.managed, m.web)
		m.move(stepDependencies)
	case stepDependencies:
		if len(m.options()) == 0 {
			return nil
		}
		m.packages = nil
		if strings.HasPrefix(m.options()[m.row], "Install") {
			m.packages = append(m.packages, m.required...)
			if strings.Contains(m.options()[m.row], "recommended") {
				m.packages = append(m.packages, m.optional...)
			}
		}
		if m.action == update {
			m.move(stepConfirm)
		} else {
			m.move(stepStorageRoots)
		}
	case stepStorageRoots:
		m.move(stepSystemService)
	case stepSystemService:
		m.move(stepConfirm)
	case stepUninstallConfirm:
		m.removal = m.row
		m.move(stepConfirm)
	case stepConfirm:
		return m.start()
	case stepComplete:
		return tea.Quit
	}
	return nil
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case tickMsg:
		m.frame++
		return m, tick()
	case progress:
		if m.log != nil {
			fmt.Fprintf(m.log, "%s %s %s\n", time.Now().Format(time.RFC3339), msg.name, msg.status)
		}
		if msg.status == "done" {
			m.taskFailure = msg.err
			if msg.err != nil && m.log != nil {
				fmt.Fprintln(m.log, "[FAIL]", msg.err)
			}
			m.move(stepComplete)
			return m, nil
		}
		if msg.status == "OK" {
			m.tasks[len(m.tasks)-1] = msg
		} else {
			m.tasks = append(m.tasks, msg)
		}
		return m, m.wait
	case tea.KeyMsg:
		key := msg.String()
		if m.step == stepInstalling {
			return m, nil
		}
		if key == "ctrl+c" || key == "q" && m.field() < 0 {
			return m, tea.Quit
		}
		if m.width < 80 || m.height < 24 {
			return m, nil
		}
		switch key {
		case "esc":
			switch m.step {
			case stepWelcome, stepComplete:
				return m, tea.Quit
			case stepDependencies, stepUninstallConfirm:
				m.move(stepWelcome)
			case stepConfirm:
				switch m.action {
				case update:
					m.move(stepDependencies)
				case uninstall:
					m.move(stepUninstallConfirm)
				default:
					m.move(stepSystemService)
				}
			default:
				m.move(m.step - 1)
			}
			return m, nil
		case "enter":
			return m, m.enter()
		case "up", "down", "tab", "shift+tab", "pgup", "pgdown":
			delta := 1
			if key == "up" || key == "shift+tab" || key == "pgup" {
				delta = -1
			}
			if n := len(m.options()); n > 0 {
				m.row = (m.row + n + delta) % n
				m.focus()
			} else {
				if key == "pgup" || key == "pgdown" {
					delta *= m.height - 11
				}
				m.scroll = max(0, min(m.scroll+delta, m.maxScroll()))
			}
			return m, nil
		case " ", "left", "right":
			if m.field() == systemIndex {
				m.system = !m.system
				m.validate()
				return m, nil
			}
		}
	}
	if i := m.field(); i >= 0 && i < len(m.inputs) && m.inputs[i].Focused() {
		var cmd tea.Cmd
		m.inputs[i], cmd = m.inputs[i].Update(msg)
		m.validate()
		return m, cmd
	}
	return m, nil
}

func run() error {
	var debug, rebuild bool
	flag.BoolVar(&debug, "debug", false, "log platform and installer diagnostics")
	flag.BoolVar(&debug, "d", false, "enable diagnostics")
	flag.BoolVar(&rebuild, "rebuild-web", false, "rebuild embedded web assets")
	flag.Parse()
	if os.Geteuid() != 0 && os.Getenv("NZBDUCK_TEST_NO_ESCALATE") != "1" {
		sudo, err := exec.LookPath("sudo")
		if err != nil {
			return err
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		fmt.Println("NZBduck needs root to install binaries and manage systemd.")
		return syscall.Exec(sudo, append([]string{"sudo", exe}, os.Args[1:]...), os.Environ())
	}
	ensureTrueColorHint()
	p, existing, err := detect(rebuild)
	if err != nil {
		return err
	}
	m := newModel(p, existing)
	log, err := os.CreateTemp("/tmp", "nzbduck-installer-*.log")
	if err != nil {
		return err
	}
	defer log.Close()
	if err = log.Chmod(0644); err != nil {
		return err
	}
	m.log = log
	if debug {
		fmt.Fprintf(log, "distro=%s manager=%s managed=%t existing=%t web=%t\n", m.distro, m.pm, m.managed, m.existing, m.web)
	}
	_, err = tea.NewProgram(m, tea.WithAltScreen()).Run()
	fmt.Println("Installer log:", log.Name())
	return errors.Join(err, m.taskFailure)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
