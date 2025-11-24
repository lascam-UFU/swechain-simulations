// src/trial_viewer.go
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/charmbracelet/bubbles/help"
	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/list"
	"github.com/charmbracelet/bubbles/paginator"
	"github.com/charmbracelet/bubbles/progress"
	"github.com/charmbracelet/bubbles/table"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"

	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/lipgloss"
	bolt "go.etcd.io/bbolt"
)

/* ---------- Flags ---------- */

var (
	flagDBDir   = flag.String("dbdir", ".", "Root directory for agent .bbolt/.bolt/.db files (navigation is clamped to this root)")
	flagWrap    = flag.Bool("wrap", true, "Wrap long lines in details/value panes")
	flagLogBuck = flag.String("logbucket", "", "Force log bucket name (default: auto detect)")
	flagOutDir  = flag.String("outdir", ".", "Directory for exports (e/x)")
)

/* ---------- Styling ---------- */

var (
	styles = struct {
		appTitle, infoBar, tabActive, tabInactive, colTitle, border, listPane, detailPane lipgloss.Style
	}{
		appTitle:    lipgloss.NewStyle().Foreground(lipgloss.Color("#7D56F4")).Bold(true),
		infoBar:     lipgloss.NewStyle().Foreground(lipgloss.Color("#A0A0A0")).Padding(0, 1),
		tabActive:   lipgloss.NewStyle().Foreground(lipgloss.Color("#00DFA2")).Bold(true).Padding(0, 1),
		tabInactive: lipgloss.NewStyle().Foreground(lipgloss.Color("#777")).Padding(0, 1),
		colTitle:    lipgloss.NewStyle().Foreground(lipgloss.Color("#00DFA2")).Bold(true),
		border:      lipgloss.NewStyle().Border(lipgloss.NormalBorder()).BorderForeground(lipgloss.Color("#444")),
		listPane:    lipgloss.NewStyle().Padding(0, 1),
		// Add extra right padding; keep left 1 so list/title align visually
		detailPane: lipgloss.NewStyle().Padding(0, 4, 0, 1), // top,right,bottom,left
	}
)

/* ---------- Domain ---------- */

type navMode int

const (
	nvFiles navMode = iota
	nvLogs
	nvBuckets
	nvKeys
)

var logBucketCandidates = []string{"journal", "logs", "events"}

type fileItem struct {
	path  string
	isDir bool
}

func (f fileItem) Title() string {
	if f.isDir {
		return "[DIR] " + filepath.Base(f.path)
	}
	return filepath.Base(f.path)
}
func (f fileItem) Description() string { return f.path }
func (f fileItem) FilterValue() string { return f.path }

type logItem struct {
	title string
	desc  string
	raw   string
	ts    int64
	seq   int64
	typ   string
}

func (l logItem) Title() string       { return l.title }
func (l logItem) Description() string { return l.desc }
func (l logItem) FilterValue() string { return l.title + " " + l.desc + " " + l.raw }

type bucketItem struct{ name string }

func (b bucketItem) Title() string       { return b.name }
func (b bucketItem) Description() string { return "bucket" }
func (b bucketItem) FilterValue() string { return b.name }

type keyItem struct {
	key  string
	size int
}

func (k keyItem) Title() string       { return k.key }
func (k keyItem) Description() string { return fmt.Sprintf("%d bytes", k.size) }
func (k keyItem) FilterValue() string { return k.key }

/* ---------- Log type filter ---------- */

type typeFilter int

const (
	tfAll    typeFilter = iota
	tfErrors            // bug, host_error, parse_error
	tfWarnErr
	tfBugs
)

func (t typeFilter) String() string {
	switch t {
	case tfAll:
		return "All"
	case tfErrors:
		return "Errors"
	case tfWarnErr:
		return "Warn+Err"
	case tfBugs:
		return "Bugs"
	default:
		return "All"
	}
}
func (t typeFilter) allows(typ string) bool {
	switch t {
	case tfAll:
		return true
	case tfErrors:
		return typ == "bug" || typ == "host_error" || typ == "parse_error"
	case tfWarnErr:
		return typ == "bug" || typ == "warn" || typ == "host_error" || typ == "parse_error"
	case tfBugs:
		return typ == "bug"
	default:
		return true
	}
}

/* ---------- Keymap + help ---------- */

type keymap struct {
	quit, help key.Binding

	up, down, top, bottom key.Binding
	left, right           key.Binding
	tab                   key.Binding
	rescan                key.Binding
	follow                key.Binding // toggle follow

	search, esc, next, prev               key.Binding
	typeCycle, typeA, typeE, typeW, typeB key.Binding
	exportAll, exportOne, wrap            key.Binding

	pagePrev, pageNext key.Binding
	tableToggle        key.Binding

	pageDown, pageUp key.Binding // pager keys
}

func newKeymap() keymap {
	return keymap{
		quit:   key.NewBinding(key.WithKeys("q", "ctrl+c"), key.WithHelp("q", "quit")),
		help:   key.NewBinding(key.WithKeys("?"), key.WithHelp("?", "toggle help")),
		up:     key.NewBinding(key.WithKeys("k"), key.WithHelp("k", "up")),
		down:   key.NewBinding(key.WithKeys("j"), key.WithHelp("j", "down")),
		top:    key.NewBinding(key.WithKeys("g"), key.WithHelp("g", "top")),
		bottom: key.NewBinding(key.WithKeys("G"), key.WithHelp("G", "bottom")),
		left:   key.NewBinding(key.WithKeys("h"), key.WithHelp("h", "up dir/back")),
		right:  key.NewBinding(key.WithKeys("l", "enter"), key.WithHelp("l/enter", "open/enter")),
		tab:    key.NewBinding(key.WithKeys("tab"), key.WithHelp("tab", "toggle logs/db")),
		rescan: key.NewBinding(key.WithKeys("R"), key.WithHelp("R", "rescan files")),
		follow: key.NewBinding(key.WithKeys("f"), key.WithHelp("f", "toggle follow")),

		search: key.NewBinding(key.WithKeys("/"), key.WithHelp("/", "filter logs")),
		esc:    key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel filter")),
		next:   key.NewBinding(key.WithKeys("n"), key.WithHelp("n", "next match")),
		prev:   key.NewBinding(key.WithKeys("N"), key.WithHelp("N", "prev match")),

		typeCycle: key.NewBinding(key.WithKeys("F"), key.WithHelp("F", "cycle types")),
		typeA:     key.NewBinding(key.WithKeys("A"), key.WithHelp("A", "types: all")),
		typeE:     key.NewBinding(key.WithKeys("E"), key.WithHelp("E", "types: errors")),
		typeW:     key.NewBinding(key.WithKeys("W"), key.WithHelp("W", "types: warn+err")),
		typeB:     key.NewBinding(key.WithKeys("B"), key.WithHelp("B", "types: bugs")),

		exportAll: key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "export page (jsonl)")),
		exportOne: key.NewBinding(key.WithKeys("x"), key.WithHelp("x", "export one")),
		wrap:      key.NewBinding(key.WithKeys("w"), key.WithHelp("w", "wrap details")),

		pagePrev:    key.NewBinding(key.WithKeys("["), key.WithHelp("[", "prev page")),
		pageNext:    key.NewBinding(key.WithKeys("]"), key.WithHelp("]", "next page")),
		tableToggle: key.NewBinding(key.WithKeys("T"), key.WithHelp("T", "toggle type table")),

		pageDown: key.NewBinding(key.WithKeys("space", "pgdn"), key.WithHelp("space/pgdn", "page down")),
		pageUp:   key.NewBinding(key.WithKeys("b", "pgup"), key.WithHelp("b/pgup", "page up")),
	}
}

/* ---------- Model ---------- */

type model struct {
	helpOn bool
	wrap   bool
	mode   navMode
	follow bool // follow tail

	keymap   keymap
	helpView help.Model

	// bounds
	rootDir    string
	currentDir string

	// components
	nav    list.Model
	detail viewport.Model
	filter textinput.Model

	// glamour markdown renderer (for help)
	glam *glamour.TermRenderer

	// paginator for logs
	pg        paginator.Model
	pageSize  int
	showTable bool

	// progress bar (animated) for export
	progress    progress.Model
	exporting   bool
	exportStart time.Time
	exportEst   time.Duration
	exportPct   float64

	// realtime tick
	realtime bool

	// state for logs
	activeDB   *bolt.DB
	activePath string
	logBucket  string
	logItems   []logItem
	lastFilter string
	tfMode     typeFilter

	// DB inspector
	curBucket string

	// table (log type counts)
	tbl table.Model

	width  int
	height int
}

/* ---------- Init ---------- */

func newModel(root string, files []fileItem) model {
	nav := list.New([]list.Item{}, list.NewDefaultDelegate(), 30, 20)
	nav.Title = "Files"
	nav.SetShowHelp(false)
	nav.DisableQuitKeybindings()

	detail := viewport.New(80, 20)

	filter := textinput.New()
	filter.Placeholder = "filter logs…"
	filter.CharLimit = 256
	filter.CursorStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("#00DFA2"))

	helpView := help.New()
	km := newKeymap()
	gr, _ := glamour.NewTermRenderer(glamour.WithAutoStyle(), glamour.WithWordWrap(80))

	// paginator
	pg := paginator.New()
	pg.PerPage = 200
	pg.Type = paginator.Dots

	// progress
	pr := progress.New(progress.WithScaledGradient("#7D56F4", "#00DFA2"))

	// table
	columns := []table.Column{
		{Title: "Type", Width: 16},
		{Title: "Count", Width: 8},
	}
	tbl := table.New(table.WithColumns(columns), table.WithHeight(12))

	m := model{
		helpOn:     false,
		wrap:       *flagWrap,
		mode:       nvFiles,
		follow:     false, // default OFF
		keymap:     km,
		helpView:   helpView,
		rootDir:    root,
		currentDir: root,
		nav:        nav,
		detail:     detail,
		filter:     filter,
		glam:       gr,
		pg:         pg,
		pageSize:   200,
		progress:   pr,
		realtime:   true,
		tbl:        tbl,
		tfMode:     tfAll,
	}

	// seed files
	items := make([]list.Item, 0, len(files))
	for _, f := range files {
		items = append(items, f)
	}
	m.nav.SetItems(items)
	if len(items) > 0 {
		m.nav.Select(0)
	}
	return m
}

func (m model) Init() tea.Cmd {
	return tea.Tick(time.Second, func(time.Time) tea.Msg { return tickMsg{} })
}

/* ---------- Messages ---------- */

type tickMsg struct{}
type exportDoneMsg struct {
	path string
	err  error
}

/* ---------- Update ---------- */

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {

	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		leftW := 40
		rightW := maxInt(40, m.width-leftW-4)
		m.nav.SetSize(leftW, m.height-8)

		// Size the details viewport to fit inside border + padding
		bw, bh := styles.border.GetFrameSize()
		pw, ph := styles.detailPane.GetFrameSize()
		m.detail.Width = maxInt(20, rightW-bw-pw)
		m.detail.Height = m.height - 8 - bh - ph

	case tickMsg:
		if m.realtime && m.activeDB != nil && m.mode == nvLogs {
			m.refreshLogs() // selection preserved unless follow & at end
		}
		if m.exporting && m.exportEst > 0 {
			el := time.Since(m.exportStart)
			p := float64(el) / float64(m.exportEst)
			if p > 0.95 {
				p = 0.95
			}
			if p < 0 {
				p = 0
			}
			m.exportPct = p
		}
		return m, tea.Tick(time.Second, func(time.Time) tea.Msg { return tickMsg{} })

	case tea.KeyMsg:
		// Globals
		switch {
		case key.Matches(msg, m.keymap.quit):
			return m, tea.Quit
		case key.Matches(msg, m.keymap.help):
			m.helpOn = !m.helpOn
		case key.Matches(msg, m.keymap.tab):
			if m.activeDB != nil {
				if m.mode == nvLogs {
					m.mode = nvBuckets
					m.refreshBuckets()
				} else if m.mode == nvBuckets || m.mode == nvKeys {
					m.mode = nvLogs
					m.refreshLogs()
				}
				m.refreshDetail()
			}
		case key.Matches(msg, m.keymap.follow):
			m.follow = !m.follow
		}

		// Per-mode
		switch m.mode {

		case nvFiles:
			switch {
			case key.Matches(msg, m.keymap.left):
				// clamp upwards to root only
				parent := filepath.Dir(m.currentDir)
				if !isWithinRoot(parent, m.rootDir) {
					parent = m.rootDir
				}
				if parent != m.currentDir {
					m.currentDir = parent
					m.reloadFilePane()
				}
			case key.Matches(msg, m.keymap.right):
				m.enterFileOrDir()
			case key.Matches(msg, m.keymap.rescan):
				m.reloadFilePane()
			}

		case nvLogs:
			switch {
			case key.Matches(msg, m.keymap.search):
				if m.activeDB != nil {
					m.filter.SetValue("")
					return m, m.filter.Focus()
				}
			case key.Matches(msg, m.keymap.esc):
				m.filter.Blur()
			case key.Matches(msg, m.keymap.next):
				m.jumpToMatch(true)
			case key.Matches(msg, m.keymap.prev):
				m.jumpToMatch(false)
			case key.Matches(msg, m.keymap.typeCycle):
				m.tfMode = (m.tfMode + 1) % 4
				m.refreshLogs()
			case key.Matches(msg, m.keymap.typeA):
				m.tfMode = tfAll
				m.refreshLogs()
			case key.Matches(msg, m.keymap.typeE):
				m.tfMode = tfErrors
				m.refreshLogs()
			case key.Matches(msg, m.keymap.typeW):
				m.tfMode = tfWarnErr
				m.refreshLogs()
			case key.Matches(msg, m.keymap.typeB):
				m.tfMode = tfBugs
				m.refreshLogs()
			case key.Matches(msg, m.keymap.exportAll):
				if m.activeDB != nil {
					m.exporting = true
					m.exportStart = time.Now()
					start, end := m.pg.GetSliceBounds(len(m.logItems))
					estMS := maxInt(300, (end-start)*10)
					m.exportEst = time.Duration(estMS) * time.Millisecond
					return m, m.doExportJSONL()
				}
			case key.Matches(msg, m.keymap.exportOne):
				if m.activeDB != nil {
					if path, err := m.exportOneSelected(); err == nil {
						m.detail.SetContent("exported to: " + path)
					} else {
						m.detail.SetContent("export error: " + err.Error())
					}
				}
			case key.Matches(msg, m.keymap.wrap):
				m.wrap = !m.wrap
				m.refreshDetail()
			case key.Matches(msg, m.keymap.pagePrev):
				if m.pg.TotalPages > 0 {
					m.pg.PrevPage()
					m.applyPage(0, false)
					m.refreshDetail()
				}
			case key.Matches(msg, m.keymap.pageNext):
				if m.pg.TotalPages > 0 {
					m.pg.NextPage()
					m.applyPage(0, false)
					m.refreshDetail()
				}
			case key.Matches(msg, m.keymap.tableToggle):
				m.showTable = !m.showTable
				m.refreshDetail()
			case key.Matches(msg, m.keymap.left):
				m.mode = nvFiles
				m.reloadFilePane()
			}

		case nvBuckets:
			switch {
			case key.Matches(msg, m.keymap.left):
				m.mode = nvLogs
				m.refreshLogs()
			case key.Matches(msg, m.keymap.right):
				m.handleEnterBucket()
			}

		case nvKeys:
			switch {
			case key.Matches(msg, m.keymap.left):
				m.mode = nvBuckets
				m.refreshBuckets()
			case key.Matches(msg, m.keymap.right):
				m.refreshValue()
			}
		}

		// Pager keys for right viewport
		switch {
		case key.Matches(msg, m.keymap.pageDown):
			m.detail.ViewDown()
		case key.Matches(msg, m.keymap.pageUp):
			m.detail.ViewUp()
		case key.Matches(msg, m.keymap.top):
			m.detail.GotoTop()
		case key.Matches(msg, m.keymap.bottom):
			m.detail.GotoBottom()
		}

		// Route filter input
		if m.filter.Focused() {
			var cmd tea.Cmd
			m.filter, cmd = m.filter.Update(msg)
			if msg.String() == "enter" && m.mode == nvLogs {
				m.lastFilter = strings.TrimSpace(m.filter.Value())
				m.filter.Blur()
				m.refreshLogs()
			}
			return m, cmd
		}

		// Route to nav list (j/k, etc.)
		var cmd tea.Cmd
		m.nav, cmd = m.nav.Update(msg)
		m.refreshDetail()
		return m, cmd
	}

	switch msg := msg.(type) {
	case exportDoneMsg:
		m.exporting = false
		m.exportPct = 1.0
		if msg.err != nil {
			m.detail.SetContent("export error: " + msg.err.Error())
		} else {
			m.detail.SetContent("exported to: " + msg.path)
		}
	}

	var cmd tea.Cmd
	m.detail, cmd = m.detail.Update(msg)
	return m, cmd
}

/* ---------- View ---------- */

func (m model) View() string {
	tabs := m.renderTabs()

	// Info bar — includes follow status
	info := styles.infoBar.Render(
		fmt.Sprintf("mode:%s dir:%s db:%s type:%s page:%d/%d filter:%q items:%d follow:%v",
			map[navMode]string{nvFiles: "Files", nvLogs: "Logs", nvBuckets: "DB/Buckets", nvKeys: "DB/Keys"}[m.mode],
			trimBase(m.currentDir, m.rootDir),
			func() string {
				if m.activePath == "" {
					return "-"
				}
				return filepath.Base(m.activePath)
			}(),
			m.tfMode.String(),
			maxInt(1, m.pg.Page+1), maxInt(1, m.pg.TotalPages),
			m.lastFilter,
			len(m.nav.Items()),
			m.follow,
		),
	)

	left := styles.colTitle.Render(m.nav.Title) + "\n" +
		styles.border.Render(styles.listPane.Render(m.nav.View()))

	rightBody := ""
	switch {
	case m.helpOn:
		rightBody = m.glamHelp()
	case m.exporting:
		rightBody = m.progress.ViewAs(m.exportPct)
	default:
		if m.filter.Focused() && m.mode == nvLogs {
			rightBody = styles.detailPane.Render(m.filter.View())
		} else {
			rightBody = styles.detailPane.Render(m.detail.View())
		}
	}
	right := styles.colTitle.Render("Details") + "\n" + styles.border.Render(rightBody)

	row := lipgloss.JoinHorizontal(lipgloss.Top, left, right)

	footer := ""
	if m.mode == nvLogs && m.pg.TotalPages > 1 {
		footer = "\n" + m.pg.View()
	}

	header := lipgloss.JoinHorizontal(lipgloss.Top, styles.appTitle.Render("swechain • trial viewer"), tabs)
	return lipgloss.JoinVertical(lipgloss.Left, header, info, row) + footer
}

func (m model) renderTabs() string {
	labels := []string{"Files", "Logs", "DB"}
	active := 0
	switch m.mode {
	case nvFiles:
		active = 0
	case nvLogs:
		active = 1
	default:
		active = 2
	}
	var parts []string
	for i, s := range labels {
		if i == active {
			parts = append(parts, styles.tabActive.Render(s))
		} else {
			parts = append(parts, styles.tabInactive.Render(s))
		}
	}
	return "  " + strings.Join(parts, " ")
}

/* ---------- Glamour help ---------- */

func (m *model) glamHelp() string {
	md := `# Help

**Global**
- q: quit · ?: toggle help · tab: toggle Logs/DB · f: toggle follow

**Files**
- j/k: move · g/G: top/bottom · h: up (clamped) · l/enter: open · R: rescan

**Logs**
- j/k, g/G: move · /: filter (Enter apply, Esc cancel) · n/N: next/prev
- F: cycle types · A/E/W/B: presets
- [ ]: prev/next page · space/pgdn: page down · b/pgup: page up
- T: toggle type table
- e: export current page (.jsonl) · x: export one (.json) · w: wrap
- Follow keeps selection at the tail when new logs arrive (toggle with f)

**DB**
- Enter on bucket → keys · h back to buckets · Enter on key → value
`
	out, _ := m.glam.Render(md)
	return out
}

/* ---------- Actions ---------- */

func (m *model) enterFileOrDir() {
	it, ok := m.nav.SelectedItem().(fileItem)
	if !ok {
		return
	}
	if it.isDir {
		m.currentDir = it.path
		m.reloadFilePane()
		return
	}
	if m.activeDB != nil {
		_ = m.activeDB.Close()
		m.activeDB = nil
	}
	db, err := bolt.Open(it.path, 0600, &bolt.Options{Timeout: 500 * time.Millisecond})
	if err != nil {
		m.detail.SetContent("open db error: " + err.Error())
		return
	}
	m.activeDB = db
	m.activePath = it.path
	m.mode = nvLogs
	m.refreshLogs()
}

/* ---------- Data loading ---------- */

func (m *model) reloadFilePane() {
	items, err := listDirItems(m.currentDir)
	if err != nil {
		m.detail.SetContent("list dir error: " + err.Error())
		return
	}
	ls := make([]list.Item, 0, len(items))
	for _, it := range items {
		ls = append(ls, it)
	}
	m.nav.Title = "Files"
	m.nav.SetItems(ls)
	if len(ls) > 0 {
		m.nav.Select(0)
	}
	m.detail.SetContent("(select a .db)")
}

// currentGlobalIndex returns the absolute index in m.logItems for the current selection.
func (m *model) currentGlobalIndex() int {
	if m.mode != nvLogs || len(m.logItems) == 0 {
		return -1
	}
	start, _ := m.pg.GetSliceBounds(len(m.logItems))
	idx := m.nav.Index()
	if idx < 0 {
		return -1
	}
	return start + idx
}

func (m *model) refreshLogs() {
	if m.activeDB == nil {
		return
	}

	// Remember where we were (before reading & rebuilding)
	prevGlobal := m.currentGlobalIndex()
	atEnd := prevGlobal >= 0 && prevGlobal == len(m.logItems)-1

	var bucketName string
	var entries []logItem
	_ = m.activeDB.View(func(tx *bolt.Tx) error {
		bucketName = m.detectLogBucket(tx)
		if bucketName == "" {
			return nil
		}
		b := tx.Bucket([]byte(bucketName))
		if b == nil {
			return nil
		}
		_ = b.ForEach(func(k, v []byte) error {
			if li := decodeLogItem(v); li != nil {
				entries = append(entries, *li)
			}
			return nil
		})
		return nil
	})
	m.logBucket = bucketName

	// text filter
	if s := strings.TrimSpace(m.lastFilter); s != "" {
		q := strings.ToLower(s)
		filtered := make([]logItem, 0, len(entries))
		for _, e := range entries {
			if strings.Contains(strings.ToLower(e.FilterValue()), q) {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}
	// type filter
	if m.tfMode != tfAll {
		filtered := make([]logItem, 0, len(entries))
		for _, e := range entries {
			if m.tfMode.allows(e.typ) {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}
	// sort ts,seq
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].ts == entries[j].ts {
			return entries[i].seq < entries[j].seq
		}
		return entries[i].ts < entries[j].ts
	})
	m.logItems = entries

	// paginator total
	total := len(entries)
	m.pg.SetTotalPages((total + m.pageSize - 1) / m.pageSize)

	// Decide where to land:
	switch {
	case total == 0:
		m.pg.Page = 0
		m.applyPage(-1, false)
	case m.follow && atEnd:
		// tail to the very end
		m.pg.Page = maxInt(0, m.pg.TotalPages-1)
		m.applyPage(-1, true) // select last on page
	case prevGlobal >= 0:
		// restore previous absolute index (or closest)
		if prevGlobal >= total {
			prevGlobal = total - 1
		}
		if prevGlobal < 0 {
			prevGlobal = 0
		}
		m.pg.Page = prevGlobal / m.pageSize
		start, _ := m.pg.GetSliceBounds(len(m.logItems))
		pageIdx := prevGlobal - start
		if pageIdx < 0 {
			pageIdx = 0
		}
		m.applyPage(pageIdx, false)
	default:
		// default: show last page but don't yank selection on each refresh
		m.pg.Page = maxInt(0, m.pg.TotalPages-1)
		m.applyPage(-1, true)
	}
}

// applyPage rebuilds the page, optionally selecting a specific index or the last item.
func (m *model) applyPage(selectIdx int, selectLast bool) {
	start, end := m.pg.GetSliceBounds(len(m.logItems))
	if start < 0 {
		start = 0
	}
	if end < 0 {
		end = 0
	}
	page := m.logItems[start:end]

	items := make([]list.Item, 0, len(page))
	for _, e := range page {
		items = append(items, e)
	}
	m.nav.Title = fmt.Sprintf("Logs (bucket: %s)", nonEmpty(m.logBucket, "?"))
	m.nav.SetItems(items)

	if len(items) > 0 {
		switch {
		case selectLast:
			m.nav.Select(len(items) - 1)
		case selectIdx >= 0 && selectIdx < len(items):
			m.nav.Select(selectIdx)
		default:
			// keep current if possible; else select 0
			if m.nav.Index() < 0 || m.nav.Index() >= len(items) {
				m.nav.Select(0)
			}
		}
	}

	// details: either table or selected item
	if m.showTable {
		m.buildTypeTable()
		m.detail.SetContent(m.tbl.View())
	} else {
		m.refreshDetail()
	}
}

func (m *model) refreshBuckets() {
	if m.activeDB == nil {
		return
	}
	var names []string
	_ = m.activeDB.View(func(tx *bolt.Tx) error {
		return tx.ForEach(func(name []byte, _ *bolt.Bucket) error {
			names = append(names, string(name))
			return nil
		})
	})
	sort.Strings(names)
	items := make([]list.Item, 0, len(names))
	for _, n := range names {
		items = append(items, bucketItem{name: n})
	}
	m.nav.Title = "Buckets"
	m.nav.SetItems(items)
	if len(items) > 0 {
		m.nav.Select(0)
	}
	m.detail.SetContent("(select a bucket)")
}

// enter selected bucket -> show keys
func (m *model) handleEnterBucket() {
	it, ok := m.nav.SelectedItem().(bucketItem)
	if !ok {
		return
	}
	m.curBucket = it.name
	m.mode = nvKeys
	m.refreshKeys()
}

func (m *model) refreshKeys() {
	if m.activeDB == nil || m.curBucket == "" {
		return
	}
	var ks []keyItem
	_ = m.activeDB.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(m.curBucket))
		if b == nil {
			return nil
		}
		c := b.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			ks = append(ks, keyItem{key: string(k), size: len(v)})
		}
		return nil
	})
	items := make([]list.Item, 0, len(ks))
	for _, k := range ks {
		items = append(items, k)
	}
	m.nav.Title = "Keys (" + m.curBucket + ")"
	m.nav.SetItems(items)
	if len(items) > 0 {
		m.nav.Select(0)
		m.refreshValue()
	} else {
		m.detail.SetContent("(bucket empty)")
	}
}

func (m *model) refreshValue() {
	it, ok := m.nav.SelectedItem().(keyItem)
	if !ok {
		return
	}
	var val []byte
	_ = m.activeDB.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(m.curBucket))
		if b == nil {
			return nil
		}
		val = b.Get([]byte(it.key))
		return nil
	})
	if len(val) == 0 {
		m.detail.SetContent("(empty)")
		return
	}
	m.detail.SetContent(pretty(string(val), m.wrap))
}

func (m *model) refreshDetail() {
	switch m.mode {
	case nvFiles:
		if it, ok := m.nav.SelectedItem().(fileItem); ok {
			if it.isDir {
				m.detail.SetContent("DIR: " + it.path)
			} else {
				m.detail.SetContent("DB: " + it.path + "\n\nPress l to open.")
			}
		}
	case nvLogs:
		if m.showTable {
			m.buildTypeTable()
			m.detail.SetContent(m.tbl.View())
			return
		}
		if it, ok := m.nav.SelectedItem().(logItem); ok {
			m.detail.SetContent(pretty(it.raw, m.wrap))
		}
	case nvBuckets:
		if it, ok := m.nav.SelectedItem().(bucketItem); ok {
			m.detail.SetContent("BUCKET: " + it.name + "\n\nPress l to list keys.")
		}
	case nvKeys:
		m.refreshValue()
	}
}

/* ---------- Helpers ---------- */

func (m *model) detectLogBucket(tx *bolt.Tx) string {
	if *flagLogBuck != "" {
		if tx.Bucket([]byte(*flagLogBuck)) != nil {
			return *flagLogBuck
		}
	}
	for _, c := range logBucketCandidates {
		if tx.Bucket([]byte(c)) != nil {
			return c
		}
	}
	var buck string
	_ = tx.ForEach(func(name []byte, b *bolt.Bucket) error {
		if buck != "" {
			return nil
		}
		c := b.Cursor()
		k, v := c.First()
		if k != nil && isLikelyJSONLog(v) {
			buck = string(name)
		}
		return nil
	})
	return buck
}

func isLikelyJSONLog(v []byte) bool {
	if len(v) == 0 || v[0] != '{' {
		return false
	}
	var tmp map[string]any
	if json.Unmarshal(v, &tmp) != nil {
		return false
	}
	_, hasTs := tmp["ts"]
	_, hasType := tmp["type"]
	return hasTs || hasType
}

func decodeLogItem(v []byte) *logItem {
	var m map[string]any
	if json.Unmarshal(v, &m) != nil {
		return nil
	}
	ts := getInt64(m["ts"])
	seq := getInt64(m["seq"])
	typ, _ := m["type"].(string)
	state, _ := m["state"].(string)
	from, _ := m["from"].(string)
	to, _ := m["to"].(string)
	runID, _ := m["run_id"].(string)

	title := fmt.Sprintf("%s  %s", time.Unix(ts, 0).Format("15:04:05"), strings.ToUpper(typ))
	desc := ""
	switch typ {
	case "state_tick":
		desc = "state=" + state
	case "transition_attempt":
		desc = fmt.Sprintf("%s -> %s", from, to)
	case "transition_result":
		desc = "current=" + state
	default:
		desc = shorten(renderOneLineJSON(m), 120)
	}
	if runID != "" {
		title += " · " + runID
	}
	raw := string(v)
	return &logItem{title: title, desc: desc, raw: raw, ts: ts, seq: seq, typ: typ}
}

/* ---------- Search ---------- */

func (m *model) jumpToMatch(next bool) bool {
	if m.lastFilter == "" || len(m.nav.Items()) == 0 {
		return false
	}
	q := strings.ToLower(m.lastFilter)
	items := m.nav.Items()
	n := len(items)
	start := m.nav.Index()
	if start < 0 {
		start = 0
	}
	for step := 1; step <= n; step++ {
		var i int
		if next {
			i = (start + step) % n
		} else {
			i = (start - step + n) % n
		}
		if li, ok := items[i].(logItem); ok {
			if strings.Contains(strings.ToLower(li.FilterValue()), q) {
				m.nav.Select(i)
				m.detail.SetContent(pretty(li.raw, m.wrap))
				return true
			}
		}
	}
	return false
}

/* ---------- Table ---------- */

func (m *model) buildTypeTable() {
	counts := map[string]int{}
	lq := strings.ToLower(m.lastFilter)
	for _, li := range m.logItems {
		if !m.tfMode.allows(li.typ) {
			continue
		}
		if lq != "" && !strings.Contains(strings.ToLower(li.FilterValue()), lq) {
			continue
		}
		counts[li.typ]++
	}
	rows := make([]table.Row, 0, len(counts))
	types := make([]string, 0, len(counts))
	for t := range counts {
		types = append(types, t)
	}
	sort.Strings(types)
	for _, t := range types {
		rows = append(rows, table.Row{t, fmt.Sprintf("%d", counts[t])})
	}
	m.tbl.SetRows(rows)
}

/* ---------- Export ---------- */

func (m *model) doExportJSONL() tea.Cmd {
	start, end := m.pg.GetSliceBounds(len(m.logItems))
	if start < 0 {
		start = 0
	}
	if end < 0 {
		end = 0
	}
	page := m.logItems[start:end]

	return func() tea.Msg {
		if len(page) == 0 {
			return exportDoneMsg{err: fmt.Errorf("no logs to export")}
		}
		base := strings.TrimSuffix(filepath.Base(m.activePath), filepath.Ext(m.activePath))
		ts := time.Now().Format("20060102-150405")
		name := fmt.Sprintf("%s.%s.%s.jsonl", base, nonEmpty(m.logBucket, "logs"), ts)
		path := filepath.Join(*flagOutDir, name)
		if err := os.MkdirAll(*flagOutDir, 0o755); err != nil {
			return exportDoneMsg{err: err}
		}
		f, err := os.Create(path)
		if err != nil {
			return exportDoneMsg{err: err}
		}
		defer f.Close()

		for _, e := range page {
			if _, err := f.WriteString(strings.TrimSpace(e.raw) + "\n"); err != nil {
				return exportDoneMsg{err: err}
			}
		}
		return exportDoneMsg{path: path, err: nil}
	}
}

func (m *model) exportOneSelected() (string, error) {
	it, ok := m.nav.SelectedItem().(logItem)
	if !ok {
		return "", fmt.Errorf("no selection")
	}
	base := strings.TrimSuffix(filepath.Base(m.activePath), filepath.Ext(m.activePath))
	ts := time.Unix(it.ts, 0).Format("20060102-150405")
	name := fmt.Sprintf("%s.%s.%06d.json", base, ts, it.seq)
	path := filepath.Join(*flagOutDir, name)
	if err := os.MkdirAll(*flagOutDir, 0o755); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if json.Valid([]byte(it.raw)) {
		_ = json.Indent(&buf, []byte(it.raw), "", "  ")
	} else {
		buf.WriteString(it.raw)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

/* ---------- FS utils ---------- */

func listDirItems(dir string) ([]fileItem, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	dirs := make([]fileItem, 0, len(ents))
	files := make([]fileItem, 0, len(ents))
	for _, e := range ents {
		info := fileItem{path: filepath.Join(dir, e.Name()), isDir: e.IsDir()}
		if e.IsDir() {
			dirs = append(dirs, info)
			continue
		}
		if isDBFile(e.Name()) {
			files = append(files, info)
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].path < dirs[j].path })
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	return append(dirs, files...), nil
}

func isDBFile(name string) bool {
	lc := strings.ToLower(name)
	return strings.HasSuffix(lc, ".bbolt") || strings.HasSuffix(lc, ".bolt") || strings.HasSuffix(lc, ".db")
}

func isWithinRoot(candidate, root string) bool {
	cleanRoot := filepath.Clean(root)
	cleanPath := filepath.Clean(candidate)
	rel, err := filepath.Rel(cleanRoot, cleanPath)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && rel != "..")
}

func trimBase(path, root string) string {
	if !isWithinRoot(path, root) {
		return path
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." {
		return "/"
	}
	return "/" + rel
}

/* ---------- misc ---------- */

func pretty(raw string, wrap bool) string {
	var buf bytes.Buffer
	if json.Valid([]byte(raw)) {
		if err := json.Indent(&buf, []byte(raw), "", "  "); err == nil {
			return buf.String()
		}
	}
	if wrap {
		return raw
	}
	return strings.ReplaceAll(raw, "\n", " ")
}
func renderOneLineJSON(m map[string]any) string { b, _ := json.Marshal(m); return string(b) }
func getInt64(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	case json.Number:
		i, _ := x.Int64()
		return i
	default:
		return 0
	}
}
func shorten(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
func nonEmpty(s, f string) string {
	if strings.TrimSpace(s) == "" {
		return f
	}
	return s
}
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

/* ---------- main ---------- */

func main() {
	flag.Parse()
	root, _ := filepath.Abs(*flagDBDir)
	items, err := listDirItems(root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "list start dir: %v\n", err)
		os.Exit(1)
	}
	p := tea.NewProgram(newModel(root, items), tea.WithAltScreen())
	if _, err := p.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "tui error: %v\n", err)
		os.Exit(1)
	}
}
