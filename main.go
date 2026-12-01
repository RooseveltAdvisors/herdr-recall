// herdr-recall: a pane recall picker for Herdr bound to prefix+shift+l.
//
// It remembers which panes you actually used (recency and visit counts) and
// lets you mark favorites, then jumps to a pane from one overlay list.
// The look and key model copy Herdr's built-in goto overlay (prefix+k) rather
// than inventing a new visual language.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/RooseveltAdvisors/vimline"
	"github.com/RooseveltAdvisors/vimline/duration"
	"github.com/RooseveltAdvisors/vimline/keys"
)

const pluginID = "RooseveltAdvisors.herdr-recall"

// recentMax is the most rows the Recently used tab lists under its title.
const recentMax = 20

const (
	tabRecent    = 0
	tabMostUsed  = 1
	tabFavorites = 2
	tabAll       = 3
	tabCount     = 4
)

const (
	sortDefault     = 0
	sortNewest      = 1 // operator viewed recently (Last)
	sortAgentNewest = 2 // agent finished / moved recently (AgentAt)
	sortAgentOldest = 3 // agent quiet longest - radar
	sortOldest      = 4
	sortMost        = 5
	sortLeast       = 6
	sortCount       = 7
)

const (
	keyReset    = "\x1b[0m"
	keyDim      = "\x1b[2m"
	keyBold     = "\x1b[1m"
	keyAccentFg = "\x1b[38;5;81m"  // accent, used for selected-row bar, key names
	keySub      = "\x1b[38;5;246m" // subtext, kept for compatibility
	keyOverlay  = "\x1b[38;5;244m" // overlay0: hints and placeholders only
	keySelectBg = "\x1b[48;5;81m"  // selected row background
	keySelectFg = "\x1b[38;5;235m" // contrast text on accent
	keyText     = "\x1b[38;5;252m" // readable body text on the panel
	keySurface  = "\x1b[38;5;238m" // mid surface colour for separators
	keyStar     = "\x1b[38;5;221m" // warm yellow favourite star
	keySecFav   = "\x1b[38;5;221m" // FAVORITES header, warm
	keySecRec   = "\x1b[38;5;81m"  // RECENT header, accent
	keySecUsed  = "\x1b[38;5;44m"  // MOST USED header, teal
	keyStBad    = "\x1b[38;5;203m" // blocked: red
	keyStBusy   = "\x1b[38;5;221m" // working: yellow
	keyStGood   = "\x1b[38;5;44m"  // done: teal
	keyStFree   = "\x1b[38;5;114m" // idle: green
	// beads-tui redshift ramp for P0..P4: red (hot/urgent) -> blue (cool).
	// Same codes as beads-tui render.go priorityP0..P3; P4 is blue (not gray)
	// so the cool end of the ramp stays blue as the captain asked.
	keyPri0 = "\x1b[38;5;196m" // red
	keyPri1 = "\x1b[38;5;208m" // orange
	keyPri2 = "\x1b[38;5;220m" // yellow
	keyPri3 = "\x1b[38;5;75m"  // light blue
	keyPri4 = "\x1b[38;5;39m"  // blue
)

// ---------------------------------------------------------------------------
// herdr CLI plumbing. Every call is the same CLI a human types.
// ---------------------------------------------------------------------------

func herdr(args ...string) ([]byte, error) {
	cmd := exec.Command("herdr", args...)
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			return out, fmt.Errorf("herdr %s: %s", strings.Join(args, " "), strings.TrimSpace(string(ee.Stderr)))
		}
		return out, fmt.Errorf("herdr %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

type rect struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

type paneRec struct {
	PaneID       string `json:"pane_id"`
	TabID        string `json:"tab_id"`
	WorkspaceID  string `json:"workspace_id"`
	Label        string `json:"label,omitempty"`
	AgentStatus  string `json:"agent_status"`
	Agent        string `json:"agent,omitempty"`
	AgentSession struct {
		Value string `json:"value,omitempty"`
	} `json:"agent_session,omitempty"`
	TerminalTitle      string `json:"terminal_title"`
	TerminalTitleStrip string `json:"terminal_title_stripped"`
	CWD                string `json:"cwd"`
	ForegroundCWD      string `json:"foreground_cwd,omitempty"`
	Focused            bool   `json:"focused"`
}

type tabRec struct {
	TabID        string `json:"tab_id"`
	WorkspaceID  string `json:"workspace_id"`
	Label        string `json:"label"`
	Focused      bool   `json:"focused"`
	ActivePaneID string `json:"-"`
}

type wsRec struct {
	WorkspaceID string `json:"workspace_id"`
	Label       string `json:"label"`
	ActiveTabID string `json:"active_tab_id"`
	Focused     bool   `json:"focused"`
}

type layoutPane struct {
	PaneID string `json:"pane_id"`
	Rect   rect   `json:"rect"`
	Focus  bool   `json:"focused"`
}

type layoutRec struct {
	TabID         string       `json:"tab_id"`
	WorkspaceID   string       `json:"workspace_id"`
	FocusedPaneID string       `json:"focused_pane_id"`
	Panes         []layoutPane `json:"panes"`
}

type snapshot struct {
	FocusedPaneID    string      `json:"focused_pane_id"`
	FocusedTabID     string      `json:"focused_tab_id"`
	FocusedWorkspace string      `json:"focused_workspace_id"`
	Panes            []paneRec   `json:"panes"`
	Tabs             []tabRec    `json:"tabs"`
	Workspaces       []wsRec     `json:"workspaces"`
	Layouts          []layoutRec `json:"layouts"`
}

func loadSnapshot() (*snapshot, error) {
	out, err := herdr("api", "snapshot")
	if err != nil {
		return nil, err
	}
	var wrap struct {
		Result struct {
			Snapshot snapshot `json:"snapshot"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &wrap); err != nil {
		return nil, fmt.Errorf("parse snapshot: %w", err)
	}
	s := &wrap.Result.Snapshot
	byTab := map[string]*tabRec{}
	for i := range s.Tabs {
		byTab[s.Tabs[i].TabID] = &s.Tabs[i]
	}
	for _, l := range s.Layouts {
		if t, ok := byTab[l.TabID]; ok && l.FocusedPaneID != "" {
			t.ActivePaneID = l.FocusedPaneID
		}
	}
	return s, nil
}

// ---------------------------------------------------------------------------
// state: visit counts, last-seen, favorites
// ---------------------------------------------------------------------------

type paneStat struct {
	Visits        int64  `json:"visits"`
	Last          int64  `json:"last"`                 // operator last viewed / focused
	AgentAt       int64  `json:"agent_at,omitempty"`   // last meaningful agent status change
	AgentSeen     string `json:"agent_seen,omitempty"` // last observed status word
	Label         string `json:"label,omitempty"`
	Note          string `json:"note,omitempty"`
	ManualBlocked bool   `json:"manual_blocked,omitempty"`
	RemindAt      int64  `json:"remind_at,omitempty"`
	Done          bool   `json:"done,omitempty"`
	DoneAt        int64  `json:"done_at,omitempty"`
	DoneState     string `json:"done_state,omitempty"`
	SnoozeMode    string `json:"snooze_mode,omitempty"`
	SnoozeState   string `json:"snooze_state,omitempty"`
	InInbox       bool   `json:"in_inbox,omitempty"`
	// Priority is beads-tui style P0..P4 when PrioritySet is true.
	// P0 is highest urgency. Unset panes carry no badge and no rank boost.
	Priority    int  `json:"priority,omitempty"`
	PrioritySet bool `json:"priority_set,omitempty"`
}

type customTab struct {
	Name  string `json:"name"`
	Sort  string `json:"sort"`
	Dir   string `json:"dir,omitempty"`
	Limit int    `json:"limit"`
	Only  string `json:"only,omitempty"`
	Where string `json:"where,omitempty"`
	Fixed bool   `json:"fixed,omitempty"`
}

type store struct {
	Version       int                  `json:"version"`
	Panes         map[string]*paneStat `json:"panes"`
	Favorites     []string             `json:"favorites"`
	TabsInit      bool                 `json:"tabs_init"`
	Tabs          []customTab          `json:"tabs,omitempty"`
	InboxOrder    []string             `json:"inbox_order,omitempty"`
	ActiveTab     int                  `json:"active_tab,omitempty"`
	ActiveTabSet  bool                 `json:"active_tab_set,omitempty"`
	ActiveSort    int                  `json:"active_sort,omitempty"`
	ActiveState   string               `json:"active_state,omitempty"`
	ActiveQuery   string               `json:"active_query,omitempty"`
	ActivePaneID  string               `json:"active_pane_id,omitempty"`
	SnoozePicks   []string             `json:"snooze_picks,omitempty"`
	ExpandedPanes map[string]bool      `json:"expanded_panes,omitempty"`
	Jev           *jevState            `json:"jev,omitempty"`
}

func (s *store) isExpanded(paneID string) bool {
	if s == nil || s.ExpandedPanes == nil {
		return false
	}
	return s.ExpandedPanes[paneID]
}

func (s *store) toggleExpanded(paneID string) bool {
	if s == nil {
		return false
	}
	if s.ExpandedPanes == nil {
		s.ExpandedPanes = map[string]bool{}
	}
	if s.ExpandedPanes[paneID] {
		delete(s.ExpandedPanes, paneID)
		return false
	}
	s.ExpandedPanes[paneID] = true
	return true
}

func defaultSnoozePicks() []string {
	return []string{"20min", "1h", "3h", "tomorrow", "clear"}
}

func (s *store) getSnoozePicks() []string {
	if s != nil && len(s.SnoozePicks) > 0 {
		return s.SnoozePicks
	}
	return defaultSnoozePicks()
}

func (s *store) pinSnoozePick(pick string) bool {
	if s == nil {
		return false
	}
	pick = strings.TrimSpace(pick)
	if pick == "" {
		return false
	}
	for _, p := range s.getSnoozePicks() {
		if strings.EqualFold(p, pick) {
			return false
		}
	}
	picks := append([]string(nil), s.getSnoozePicks()...)
	if len(picks) > 0 && strings.EqualFold(picks[len(picks)-1], "clear") {
		picks = append(picks[:len(picks)-1], pick, "clear")
	} else {
		picks = append(picks, pick)
	}
	s.SnoozePicks = picks
	return true
}

func (s *store) removeSnoozePick(idx int) bool {
	if s == nil {
		return false
	}
	picks := s.getSnoozePicks()
	if idx < 0 || idx >= len(picks) || len(picks) <= 1 {
		return false
	}
	s.SnoozePicks = append(picks[:idx], picks[idx+1:]...)
	return true
}

type view struct {
	Kind string
	Idx  int
}

var (
	configDirOnce sync.Once
	configDirVal  string
)

func configDir() string {
	configDirOnce.Do(func() { configDirVal = resolveConfigDir() })
	return configDirVal
}

// resolveConfigDir answers with the herdr CLI directory and falls back to
// the deterministic encoded layout herdr uses. Cross-process serialization
// holds while every process resolves one directory: the memo plus this
// byte-identical fallback give that on this platform, and a herdr layout
// whose real config dir differs from the encoded fallback would still split
// writers.
func resolveConfigDir() string {
	if v := os.Getenv("HERDR_PLUGIN_CONFIG_DIR"); v != "" {
		return v
	}
	out, err := herdr("plugin", "config-dir", pluginID)
	if err == nil {
		if d := strings.TrimSpace(string(out)); d != "" {
			return d
		}
	}
	enc := strings.ReplaceAll(pluginID, "R", "%52")
	enc = strings.ReplaceAll(enc, "A", "%41")
	return filepath.Join(os.Getenv("HOME"), ".config", "herdr", "plugins", "config", enc)
}

func statePath() string { return filepath.Join(configDir(), "recall.json") }

// proven holds the recall.json bytes this process last loaded, adopted, or
// saved: the content fingerprint a long-lived picker compares before
// touching shared state, so a concurrent hook or CLI write is never
// overwritten by a stale copy. The bytes decide, so an external write that
// reuses a coarse modtime is still adopted. They are also the held dataset
// without this process's unsaved changes, so every recreation check and
// every re-materialization after a refused save reads them, never the live
// store.
var proven atomic.Value // []byte

// loadFailed records that the last read of recall.json hit a real error, so
// the in-memory store is unproven against disk and must not be written back
// over whatever is there.
var loadFailed atomic.Bool

// saveTaint marks the store tainted while a refused save could not be
// rolled back: the in-memory store may carry unsaved state that must never
// reach disk until a clean reload proves the state again.
var saveTaint atomic.Bool

// stateVanished marks a vanish episode open: this process saw recall.json
// gone, or saw it come back as a recreation of the proven state (see
// recreatesState). The episode stays open until the held dataset is proven
// on disk again, by a landed save or by adopting bytes that prove
// continuation.
var stateVanished atomic.Bool

func stampStore(b []byte) {
	proven.Store(b)
}

func provenBytes() []byte {
	b, _ := proven.Load().([]byte)
	return b
}

// provenState parses the proven bytes into a store of its own. With nothing
// proven yet it is the fresh state loadStore starts from.
func provenState() *store {
	if s, err := parseStore(provenBytes()); err == nil {
		return s
	}
	return &store{Version: 1, Panes: map[string]*paneStat{}}
}

// pinned reports whether the pane carries state no writer may drop: a note,
// a manual block, a reminder, or a favorite. prune keeps these.
func (s *store) pinned(id string) bool {
	ps := s.Panes[id]
	return s.isFavorite(id) || ps != nil && (ps.Note != "" || ps.ManualBlocked || ps.RemindAt > 0)
}

// pruneKeep is the history window prune keeps for closed panes.
const pruneKeep = 200

// recreatesState reports whether the store on disk is a recreation of the
// proven state instead of a writer's continuation of it. Inside a vanish
// episode only a file that continues the proven state may replace it.
// Outside one, a file that strips a content unit only a picker removes was
// built again, and so was one that misses a proven pane prune could not
// have dropped. A missing proven pane is a prune's work only when
// the file carries a full keep window of panes ranked at or above it: prune
// drops just the tail of a closed set it has a window to drop. A held pin
// proves nothing for a missing pane: a writer may un-pin and prune it for
// real. Either finding opens the episode. The proven state is the reference,
// so this process's own unsaved changes are no evidence either way.
func recreatesState(disk *store) bool {
	held := provenState()
	if stateVanished.Load() {
		return !continues(held, disk)
	}
	if strips(held, disk) {
		stateVanished.Store(true)
		return true
	}
	for id, hp := range held.Panes {
		if disk.Panes[id] != nil {
			continue
		}
		ahead := 0
		for _, dp := range disk.Panes {
			if dp.Last >= hp.Last {
				ahead++
			}
		}
		if ahead < pruneKeep {
			stateVanished.Store(true)
			return true
		}
	}
	return false
}

// continues reports whether disk carries every pane of held and every
// content unit on it: each note, manual block, reminder, and favorite, each
// tab, and each Jev weight. A file that reappears during a vanish episode
// must prove that before it replaces the held dataset.
func continues(held, disk *store) bool {
	for id := range held.Panes {
		if disk.Panes[id] == nil {
			return false
		}
	}
	for _, id := range held.Favorites {
		if !disk.isFavorite(id) {
			return false
		}
	}
	if held.Jev != nil {
		for k := range held.Jev.Weights {
			if disk.Jev == nil {
				return false
			}
			if _, ok := disk.Jev.Weights[k]; !ok {
				return false
			}
		}
	}
	return !strips(held, disk)
}

// strips reports whether disk dropped a content unit of held that only a
// picker removes: the note, manual block, or reminder of a pane disk still
// carries, or a tab. No hook or command clears these, so a changed file that
// lacks one does not prove it continues the held state. Favorites and Jev
// weights are left to the episode check: the favorite and jev reset
// commands remove them for real, any number of times in one idle gap.
func strips(held, disk *store) bool {
	for id, hp := range held.Panes {
		dp := disk.Panes[id]
		if dp != nil && (hp.Note != "" && dp.Note == "" || hp.ManualBlocked && !dp.ManualBlocked || hp.RemindAt > 0 && dp.RemindAt == 0) {
			return true
		}
	}
	for _, ht := range held.Tabs {
		found := false
		for _, dt := range disk.Tabs {
			if dt.Name == ht.Name {
				found = true
				break
			}
		}
		if !found {
			return true
		}
	}
	return false
}

// refreshStore adopts on-disk writes made by hook or CLI processes since this
// process last loaded or saved recall.json. It reloads only when the file
// content changed, so rows stay frozen while no other writer ran.
func refreshStore(st *store) *store {
	b, err := os.ReadFile(statePath())
	if err != nil {
		loadFailed.Store(!os.IsNotExist(err))
		if os.IsNotExist(err) {
			stateVanished.Store(true)
		}
		return st
	}
	if p := provenBytes(); p != nil && bytes.Equal(b, p) {
		loadFailed.Store(false)
		return st
	}
	fresh, perr := parseStore(b)
	if perr != nil {
		loadFailed.Store(true)
		return st
	}
	loadFailed.Store(false)
	if recreatesState(fresh) {
		return st
	}
	stateVanished.Store(false)
	stampStore(b)
	return fresh
}

// storeLock serializes read-modify-write cycles on recall.json across the
// long-lived picker and the short-lived hook and CLI processes, while they
// resolve one config directory (see resolveConfigDir). Without it the last
// full-file write wins and erases concurrent visits, un-done threads, and
// prune results.
type storeLock struct{ f *os.File }

func lockPath() string { return filepath.Join(configDir(), "recall.lock") }

func (l *storeLock) acquire() error {
	if l.f != nil {
		return nil
	}
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(lockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return err
	}
	l.f = f
	return nil
}

func (l *storeLock) release() {
	if l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
	l.f = nil
}

func (l *storeLock) held() bool { return l.f != nil }

// cleanReload replaces the in-memory store with the proven bytes on disk and
// clears the taint: only a reload can show the state again after a failed
// rollback. It judges the file the way the refresh does: a file gone on its
// watch opens the vanish episode, and bytes that are a recreation of the
// proven state prove nothing and never replace the held dataset.
func cleanReload(lk *storeLock) (*store, error) {
	_ = lk.acquire()
	b, err := os.ReadFile(statePath())
	if err != nil {
		if os.IsNotExist(err) {
			stateVanished.Store(true)
		}
		return nil, err
	}
	fresh, err := parseStore(b)
	if err != nil {
		return nil, err
	}
	if recreatesState(fresh) {
		return nil, errors.New("recall.json rebuilt, state unproven")
	}
	loadFailed.Store(false)
	saveTaint.Store(false)
	stateVanished.Store(false)
	stampStore(b)
	return fresh, nil
}

// persistStore writes st under the held lock. A refused write rolls the
// uncommitted mutation back by reloading the store from disk under the lock,
// so nothing unsaved lingers, and reports the refusal. When that reload
// fails the store is tainted, and nothing it holds may persist until a clean
// reload proves the state again. The taint never blocks re-materialization:
// inside an open vanish episode the proven state, which is the held dataset
// without the refused mutation, is written back instead.
func persistStore(lk *storeLock, st *store) (*store, error) {
	write := func(s *store) error {
		if !lk.held() {
			return errors.New("recall.lock unavailable")
		}
		return saveStore(s)
	}
	if saveTaint.Load() {
		fresh, err := cleanReload(lk)
		if err == nil {
			return fresh, errors.New("recall state reloaded from disk")
		}
		if !stateVanished.Load() {
			return st, err
		}
		held := provenState()
		if err := write(held); err != nil {
			return st, err
		}
		saveTaint.Store(false)
		return held, errors.New("last action not applied - repeat it")
	}
	err := write(st)
	if err == nil {
		return st, nil
	}
	if fresh, rerr := cleanReload(lk); rerr == nil {
		return fresh, err
	}
	saveTaint.Store(true)
	return st, err
}

// saveNote keeps every note on screen until the operator has seen it, so no
// save and no other status write can clear a note that was never rendered.
// Refusals outrank successes: the newest refusal shows first, coalesced with
// every pending note of the same text and counted, and no success shows
// while a refusal is pending. The status line clips at the pane width, so a
// note can reach the screen as a head of itself; what the emitted frame
// displays is what marks it seen.
type saveNote struct {
	recs []noteRec // notes no frame has shown yet, oldest first
	last string    // the note a frame showed last, until a landed save clears it
}

// noteRec is one note the operator must see. ok marks a success. tok is the
// retry token of the refused mutation a refusal reports: an opaque identity
// stamped on it at refusal, which only a later save of the same mutation
// carries, so a landed save with it is the operator's retry. Zero means no
// retry context.
type noteRec struct {
	text string
	tok  uint64
	ok   bool
}

// composedNote acknowledges a landed save while a refused action is still
// not applied.
const composedNote = "saved; earlier action was not applied - repeat it"

// viewTok is the retry token every view autosave carries, so the next
// autosave that lands is the retry of a refused one. The tokens stamped on
// refused in-place mutations count up from it.
const viewTok uint64 = 1

// post queues a note the operator must see, such as an overlay action
// ignored because its list changed. Overlay frames carry no status line, so
// the note waits for a frame that does.
func (n *saveNote) post(text string) string {
	n.push(noteRec{text: text})
	return n.keep(text)
}

// push queues r as the newest note. A refusal supersedes every older
// success, which must never show after it, and a refused autosave, which
// reports itself only while no other refusal is pending.
func (n *saveNote) push(r noteRec) {
	if !r.ok {
		n.recs = slices.DeleteFunc(n.recs, func(p noteRec) bool { return p.ok || p.tok == viewTok })
	}
	n.recs = append(n.recs, r)
}

// find returns the index of the note stamped with tok, or -1.
func (n *saveNote) find(tok uint64) int {
	return slices.IndexFunc(n.recs, func(r noteRec) bool { return tok != 0 && r.tok == tok })
}

// refuse records the refusal of a save that carried tok as the newest note.
// A refused mutation that already has a note moves it there, and every other
// refusal queues its own, so no refusal erases another. A refused autosave
// queues one only while no other refusal is pending.
func (n *saveNote) refuse(err error, tok uint64) string {
	text := "not saved: " + err.Error()
	i := n.find(tok)
	if i >= 0 {
		n.recs = slices.Delete(n.recs, i, i+1)
	}
	if i >= 0 || tok != viewTok || !slices.ContainsFunc(n.recs, func(r noteRec) bool { return !r.ok }) {
		n.push(noteRec{text: text, tok: tok})
	}
	return n.keep(text)
}

// next returns the note the next frame shows and its text on the status
// line: the newest refusal ahead of any success, standing for every pending
// note of the same text and counted when that is more than one action.
func (n *saveNote) next() (noteRec, string) {
	top := -1
	for i, r := range n.recs {
		if top < 0 || !r.ok || n.recs[top].ok {
			top = i
		}
	}
	if top < 0 {
		return noteRec{}, ""
	}
	t := n.recs[top]
	count := 0
	for _, r := range n.recs {
		if r.ok == t.ok && r.text == t.text {
			count++
		}
	}
	switch {
	case t.ok || count == 1:
		return t, t.text
	case t.text == composedNote:
		return t, fmt.Sprintf("saved; %d earlier actions were not applied - repeat them", count)
	}
	return t, fmt.Sprintf("%d actions: %s", count, t.text)
}

// keep returns the note the next frame shows, so no later status write, such
// as leaving an overlay, replaces a note the operator never saw.
func (n *saveNote) keep(status string) string {
	if _, text := n.next(); text != "" {
		return text
	}
	return status
}

// landed returns the status to show after a save carrying tok landed. A note
// a frame has shown clears. The refusal stamped with tok was just retried,
// so its note retires. Every other refusal that still has a retry context
// turns into the composed note, which acknowledges the save first and keeps
// the refused action visible and repeatable second. A retry that leaves none
// reads plain "saved".
func (n *saveNote) landed(status string, tok uint64) string {
	if status == n.last {
		status = ""
	}
	n.last = ""
	i := n.find(tok)
	if i >= 0 {
		n.recs = slices.Delete(n.recs, i, i+1)
	}
	pending := false
	for j := range n.recs {
		if n.recs[j].tok != 0 {
			n.recs[j].text = composedNote
			pending = true
		}
	}
	if i >= 0 && !pending {
		n.push(noteRec{text: "saved", ok: true})
	}
	return n.keep(status)
}

// stale ends the retry context of every refused in-place mutation once no
// overlay is open. A refusal whose overlay closed cannot be retried in place
// any more: it keeps its text, and no later save turns it into a repeat
// instruction. The view autosave keeps its context.
func (n *saveNote) stale() {
	for i := range n.recs {
		if n.recs[i].tok != viewTok {
			n.recs[i].tok = 0
		}
	}
}

// rendered marks the note seen once the emitted frame displays it, together
// with every pending note it stands for.
func (n *saveNote) rendered(frame string) {
	t, text := n.next()
	if text == "" {
		return
	}
	seen := strings.Contains(frame, text)
	// Clipping cuts the note's tail, never its head, so an emitted status
	// line is exactly a head of the note. That visible head marks it seen.
	for _, line := range strings.Split(strings.ReplaceAll(frame, "\r\n", "\n"), "\n") {
		if line := stripANSI(line); line != "" && strings.HasPrefix(text, line) {
			seen = true
		}
	}
	if seen {
		n.last = text
		n.recs = slices.DeleteFunc(n.recs, func(r noteRec) bool { return r.ok == t.ok && r.text == t.text })
	}
}

// commitNote stores text on the pane captured when the note opened and labels
// the status from the label captured with it.
func commitNote(st *store, paneID, label, text string) string {
	ps := st.ensurePane(paneID)
	ps.Note = strings.TrimSpace(text)
	if ps.Note != "" {
		ps.Done = false
		return "note saved: " + label
	}
	return "note cleared: " + label
}

// commitTeaching records t in the store and saves it. Only a landed save
// appends t to the learning log, so a refused teach leaves no record behind
// and its retry appends exactly once.
func commitTeaching(st *store, t jevTeaching, save func() bool) bool {
	recordJevTeaching(st, t)
	if !save() {
		return false
	}
	_ = logJevTeaching(t)
	return true
}

// undoDone reverts the done marker behind mark and returns the mark that
// stays armed. Only a landed save spends it: a refused save rolls the marker
// back and keeps the mark, so the next z retries the same undo. The e handler
// arms the mark the same way, only on a landed save.
func undoDone(st *store, mark string, save func() bool) string {
	ps := st.Panes[mark]
	if ps == nil {
		return mark
	}
	ps.Done = false
	ps.DoneState = ""
	st.addToInbox(mark)
	if save() {
		return ""
	}
	return mark
}

func loadStore() (*store, error) {
	b, err := os.ReadFile(statePath())
	if err != nil {
		loadFailed.Store(!os.IsNotExist(err))
		if os.IsNotExist(err) {
			return &store{Version: 1, Panes: map[string]*paneStat{}}, nil
		}
		return nil, err
	}
	s, perr := parseStore(b)
	if perr != nil {
		loadFailed.Store(true)
		return nil, perr
	}
	loadFailed.Store(false)
	stampStore(b)
	return s, nil
}

func parseStore(b []byte) (*store, error) {
	s := &store{Version: 1, Panes: map[string]*paneStat{}}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, err
	}
	if s.Panes == nil {
		return nil, errors.New("recall.json has no panes")
	}
	if !s.TabsInit {
		s.Tabs = defaultTabs()
		s.TabsInit = true
	}
	// Later was inserted at index 2. Shift a saved index so Recent stays Recent.
	if s.Version < 2 {
		if s.ActiveTab >= 2 {
			s.ActiveTab++
		}
		s.Version = 2
	}
	// Bump persisted 20 limits to 50 so Most used fills the popup.
	for i := range s.Tabs {
		if s.Tabs[i].Limit == 20 {
			s.Tabs[i].Limit = 50
		}
	}
	return s, nil
}

func defaultTabs() []customTab {
	return []customTab{
		{Name: "Recent", Sort: "last", Limit: 50, Fixed: true},
		{Name: "Most used", Sort: "times", Limit: 50, Fixed: true},
	}
}

func views(st *store) []view {
	out := []view{{Kind: "favorites"}, {Kind: "inbox"}, {Kind: "later"}}
	for i := range st.Tabs {
		out = append(out, view{Kind: "custom", Idx: i})
	}
	out = append(out, view{Kind: "all"})
	if transcriptsEnabled() {
		out = append(out, view{Kind: "transcripts"})
	}
	return out
}

func viewName(st *store, v view) string {
	switch v.Kind {
	case "inbox":
		return "Inbox"
	case "later":
		return "Later"
	case "transcripts":
		return "Transcripts"
	case "all":
		return "All"
	case "favorites":
		return "Favorites"
	default:
		if v.Idx >= 0 && v.Idx < len(st.Tabs) {
			return st.Tabs[v.Idx].Name
		}
		return "Tab"
	}
}

func viewNames(st *store) []string {
	vs := views(st)
	names := make([]string, len(vs))
	for i, v := range vs {
		names[i] = viewName(st, v)
	}
	return names
}

// openTab restores the tab the captain left. A fresh store still opens
// Inbox. Index 0 is both "unset" and Favorites, so Favorites sticks only
// after a session has saved active_tab_set.
// tabJumpLetters maps a browse letter to a tab index. Fixed tabs keep
// i, r, f, m, and a. A custom tab takes the first free letter of its name.
func tabJumpLetters(st *store) map[string]int {
	vs := views(st)
	out := map[string]int{}
	claim := func(letter string, idx int) {
		if letter == "" {
			return
		}
		if _, taken := out[letter]; taken {
			return
		}
		out[letter] = idx
	}
	for i, v := range vs {
		switch v.Kind {
		case "inbox":
			claim("i", i)
		case "later":
			claim("l", i)
		case "transcripts":
			claim("t", i)
		case "favorites":
			claim("f", i)
		case "all":
			claim("a", i)
		default:
			name := strings.ToLower(viewName(st, v))
			switch name {
			case "recent":
				claim("r", i)
			case "most used":
				claim("m", i)
			default:
				for _, r := range name {
					if r < 'a' || r > 'z' {
						continue
					}
					s := string(r)
					if _, taken := out[s]; taken {
						continue
					}
					claim(s, i)
					break
				}
			}
		}
	}
	return out
}

func registerGoChords(d *keys.Dispatcher, st *store) {
	chords := map[string]string{"g": "goto-top"}
	jumps := tabJumpLetters(st)
	var hint []string
	seen := map[string]bool{}
	add := func(letter string) {
		idx, ok := jumps[letter]
		if !ok || seen[letter] {
			return
		}
		seen[letter] = true
		chords[letter] = fmt.Sprintf("goto:%d", idx)
		hint = append(hint, letter+" "+viewName(st, views(st)[idx]))
	}
	for _, letter := range []string{"i", "l", "t", "r", "f", "m", "a"} {
		add(letter)
	}
	var extra []string
	for letter := range jumps {
		if !seen[letter] {
			extra = append(extra, letter)
		}
	}
	sort.Strings(extra)
	for _, letter := range extra {
		add(letter)
	}
	hint = append(hint, "g top")
	d.Register("g", chords, strings.Join(hint, "  "))
}

func openTab(st *store) int {
	vs := views(st)
	inbox := 0
	for i, v := range vs {
		if v.Kind == "inbox" {
			inbox = i
			break
		}
	}
	if (st.ActiveTabSet || st.ActiveTab > 0) && st.ActiveTab >= 0 && st.ActiveTab < len(vs) {
		return st.ActiveTab
	}
	return inbox
}

func saveStore(s *store) error {
	if loadFailed.Load() {
		return errors.New("recall.json unreadable")
	}
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := statePath() + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, statePath()); err != nil {
		return err
	}
	stateVanished.Store(false)
	stampStore(b)
	return nil
}

// prune drops history for panes that are closed. A live pane keeps its triage
// state no matter how long it sits, so review history never evaporates.
func (s *store) prune(live map[string]bool, keep int) {
	type kv struct {
		id string
		ts int64
	}
	var all []kv
	for id, st := range s.Panes {
		if live[id] {
			continue
		}
		all = append(all, kv{id, st.Last})
	}
	if len(all) <= keep {
		return
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ts > all[j].ts })
	for _, e := range all[keep:] {
		if !s.pinned(e.id) {
			delete(s.Panes, e.id)
		}
	}
	for id := range s.ExpandedPanes {
		if !live[id] {
			delete(s.ExpandedPanes, id)
		}
	}
}

func (s *store) ensurePane(id string) *paneStat {
	if s.Panes == nil {
		s.Panes = map[string]*paneStat{}
	}
	ps := s.Panes[id]
	if ps == nil {
		ps = &paneStat{}
		s.Panes[id] = ps
	}
	return ps
}

func (s *store) isFavorite(id string) bool {
	for _, f := range s.Favorites {
		if f == id {
			return true
		}
	}
	return false
}

func (s *store) toggleFavorite(id string) bool {
	if s.isFavorite(id) {
		out := s.Favorites[:0]
		for _, f := range s.Favorites {
			if f != id {
				out = append(out, f)
			}
		}
		s.Favorites = out
		return false
	}
	s.Favorites = append(s.Favorites, id)
	return true
}

// recordFocus bumps the currently focused pane.
func recordFocus() (string, error) {
	snap, err := loadSnapshot()
	if err != nil {
		return "", err
	}
	id := snap.FocusedPaneID
	if id == "" {
		return "", fmt.Errorf("no focused pane in snapshot")
	}
	if isFloaxScratch(snap, id) {
		return id, nil
	}
	label := paneLabel(snap, id)
	lk := &storeLock{}
	if err := lk.acquire(); err != nil {
		return "", err
	}
	defer lk.release()
	st, err := loadStore()
	if err != nil {
		return "", err
	}
	now := time.Now().Unix()
	ps := st.ensurePane(id)

	// Deduplicate focus hooks: Herdr emits both workspace.focused and tab.focused
	// on focus transitions, and rapid switching can fire back-to-back hooks within
	// milliseconds. If the same pane was recorded within the last 3 seconds,
	// refresh its timestamp and label without double-incrementing the visit counter.
	if st.ActivePaneID == id && now-ps.Last < 3 {
		ps.Last = now
		if label != "" {
			ps.Label = label
		}
		return id, saveStore(st)
	}

	st.ActivePaneID = id
	ps.Visits++
	ps.Last = now
	if label != "" {
		ps.Label = label
	}
	// Only real work un-Dones a thread. Viewing a pane flips done to idle in
	// Herdr, and that is the operator reading, not the agent moving.
	if ps.Done {
		if w := liveStatusWord(snap, id); w == "working" || w == "blocked" {
			ps.Done = false
		}
	}
	st.prune(liveSet(snap), pruneKeep)
	return id, saveStore(st)
}

// pruneClosedPanes prunes panes that are no longer live in Herdr without recording a visit.
func pruneClosedPanes() error {
	snap, err := loadSnapshot()
	if err != nil {
		return err
	}
	lk := &storeLock{}
	if err := lk.acquire(); err != nil {
		return err
	}
	defer lk.release()
	st, err := loadStore()
	if err != nil {
		return err
	}
	st.prune(liveSet(snap), pruneKeep)
	return saveStore(st)
}

func liveSet(s *snapshot) map[string]bool {
	live := make(map[string]bool, len(s.Panes))
	for _, p := range s.Panes {
		live[p.PaneID] = true
	}
	return live
}

// baselineState stores the status word recorded when a thread left Inbox.
// An empty status becomes "none" so the first real status counts as new work.
func baselineState(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// activityChanged reports whether the agent did something new since baseline.
// done -> idle only flips Herdr's seen marker when the operator views a pane,
// so that pair is the operator reading, not new work. An empty baseline is a
// legacy row with no record, and it honours whatever the row already says.
func activityChanged(now, baseline string) bool {
	if now == "" || baseline == "" || now == baseline {
		return false
	}
	if now == "idle" && baseline == "done" {
		return false
	}
	return true
}

// observeAgentActivity stamps AgentAt when the agent status changes in a
// meaningful way (start work, finish, block). Operator view time stays in Last.
// Returns true when the store changed and should be saved.
func observeAgentActivity(s *snapshot, st *store, now int64) bool {
	if s == nil || st == nil {
		return false
	}
	changed := false
	for _, p := range s.Panes {
		if isFloaxScratch(s, p.PaneID) {
			continue
		}
		sw := statusWord(p.AgentStatus)
		if sw == "" || sw == "unknown" || sw == "none" {
			continue
		}
		ps, ok := st.Panes[p.PaneID]
		if !ok {
			title := paneLabel(s, p.PaneID)
			if title == "" {
				continue
			}
			ps = st.ensurePane(p.PaneID)
		}
		if ps.AgentSeen == "" {
			// First observation: establish baseline status without falsifying timestamps
			ps.AgentSeen = sw
			changed = true
			continue
		}
		if activityChanged(sw, ps.AgentSeen) {
			ps.AgentSeen = sw
			ps.AgentAt = now
			if sw == "done" {
				ps.DoneAt = now
			}
			changed = true
			continue
		}
		if ps.AgentSeen != sw {
			ps.AgentSeen = sw
			changed = true
		}
	}
	return changed
}

func liveStatusWord(s *snapshot, id string) string {
	if s == nil {
		return ""
	}
	for _, p := range s.Panes {
		if p.PaneID == id {
			return statusWord(p.AgentStatus)
		}
	}
	return ""
}

func paneLabel(s *snapshot, id string) string {
	return displayLabel(s, id, "")
}

// ---------------------------------------------------------------------------
// jump: workspace, tab, then geometry hops until the pane is focused
// ---------------------------------------------------------------------------

func jumpTo(paneID string) error {
	snap, err := loadSnapshot()
	if err != nil {
		return err
	}
	live := false
	for _, p := range snap.Panes {
		if p.PaneID == paneID {
			live = true
			break
		}
	}
	if !live {
		return fmt.Errorf("that pane is closed")
	}
	return focusPane(paneID)
}

func resolveHerdrSocket() string {
	if sock := os.Getenv("HERDR_SOCKET_PATH"); sock != "" {
		return sock
	}
	session := os.Getenv("HERDR_SESSION")
	if session == "" {
		session = "wiseman"
	}
	home, err := os.UserHomeDir()
	if err == nil {
		p := filepath.Join(home, ".config/herdr/sessions", session, "herdr.sock")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func closePopup() error {
	sock := resolveHerdrSocket()
	if sock == "" {
		return errors.New("herdr socket not found")
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
	req, err := json.Marshal(map[string]any{
		"id":     "recall-close-popup",
		"method": "popup.close",
		"params": map[string]any{},
	})
	if err != nil {
		return err
	}
	if _, err := conn.Write(append(req, '\n')); err != nil {
		return err
	}
	var resp struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(conn).Decode(&resp); err != nil && err != io.EOF {
		return err
	}
	if resp.Error != nil && resp.Error.Code != "popup_not_open" {
		return fmt.Errorf("popup.close: %s", resp.Error.Message)
	}
	return nil
}

// focusPane uses herdr's pane.focus API. Direction hops miss panes that are
// not a neighbor, so Enter looked like it did nothing.
func focusPane(paneID string) error {
	sock := resolveHerdrSocket()
	if sock == "" {
		return fmt.Errorf("herdr socket not found")
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return err
	}
	defer conn.Close()
	req, err := json.Marshal(map[string]any{
		"id":     "recall-focus",
		"method": "pane.focus",
		"params": map[string]string{"pane_id": paneID},
	})
	if err != nil {
		return err
	}
	if _, err := conn.Write(append(req, '\n')); err != nil {
		return err
	}
	var resp struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	dec := json.NewDecoder(conn)
	if err := dec.Decode(&resp); err != nil {
		return err
	}
	if resp.Error != nil {
		return fmt.Errorf("%s", resp.Error.Message)
	}
	return nil
}

// ---------------------------------------------------------------------------
// picker frame: same shape as the built-in goto overlay
// ---------------------------------------------------------------------------

type row struct {
	PaneID          string
	WorkspaceID     string
	Workspace       string
	Agent           string
	CWD             string
	Label           string
	Note            string
	Section         string
	Visits          int64
	Last            int64 // operator viewed
	AgentAt         int64 // agent last meaningful status change
	Status          string
	Fav             bool
	ManualBlocked   bool
	RemindAt        int64
	Done            bool
	DoneAt          int64
	DoneState       string
	SnoozeMode      string
	SnoozeState     string
	Priority        int
	PrioritySet     bool
	TabID           string   `json:"tab_id,omitempty"`
	IsSubpane       bool     `json:"is_subpane,omitempty"`
	ParentPaneID    string   `json:"parent_pane_id,omitempty"`
	SubpaneCount    int      `json:"subpane_count,omitempty"`
	SubpaneIDs      []string `json:"subpane_ids,omitempty"`
	SubpanePos      string   `json:"subpane_pos,omitempty"`
	TreeBranch      string   `json:"tree_branch,omitempty"`
	Expanded        bool     `json:"expanded,omitempty"`
	PaneName        string   `json:"pane_name,omitempty"`
	IsActiveInTab   bool     `json:"is_active_in_tab,omitempty"`
	ActivePaneIdent string   `json:"active_pane_ident,omitempty"`
}

// isFloaxScratch reports herdr-floax scratch panes. Parked floax lives in a
// workspace labeled "floax" with a default tab name "1". Docked floax uses
// pane label "⌂ floax". Those are not agent work threads for recall.
func isFloaxScratch(s *snapshot, id string) bool {
	if s == nil || id == "" {
		return false
	}
	var p *paneRec
	for i := range s.Panes {
		if s.Panes[i].PaneID == id {
			p = &s.Panes[i]
			break
		}
	}
	if p == nil {
		return false
	}
	wsID := p.WorkspaceID
	for _, t := range s.Tabs {
		if t.TabID == p.TabID {
			if wsID == "" {
				wsID = t.WorkspaceID
			}
			lab := strings.TrimSpace(strings.ToLower(t.Label))
			if lab == "floax" || strings.Contains(lab, "floax") {
				return true
			}
			break
		}
	}
	for _, w := range s.Workspaces {
		if w.WorkspaceID == wsID {
			lab := strings.TrimSpace(strings.ToLower(w.Label))
			if lab == "floax" {
				return true
			}
			break
		}
	}
	paneLab := strings.TrimSpace(strings.ToLower(p.Label))
	if paneLab == "floax" || strings.Contains(paneLab, "floax") {
		return true
	}
	// Plugin title uses a house marker before "floax".
	if strings.Contains(strings.ToLower(p.TerminalTitleStrip), "floax") ||
		strings.Contains(strings.ToLower(p.TerminalTitle), "floax") {
		return true
	}
	return false
}

func paneName(p *paneRec, stored string) string {
	if p == nil {
		if stored != "" && !strings.Contains(stored, ":") {
			return strings.TrimSpace(stored)
		}
		return ""
	}
	if name := strings.TrimSpace(p.Label); name != "" && name != "⌂ floax" {
		return name
	}
	title := strings.TrimSpace(p.TerminalTitleStrip)
	if title == "" {
		title = strings.TrimSpace(p.TerminalTitle)
	}
	if title != "" && !strings.HasPrefix(title, "π -") && !strings.HasPrefix(title, "pi -") &&
		!strings.Contains(title, "wiseman") && title != "bash" && title != "zsh" {
		return title
	}
	if stored != "" && !strings.Contains(stored, ":") {
		return strings.TrimSpace(stored)
	}
	return ""
}

// displayLabel is the Herdr tab name only, the same label prefix k uses
// for a tab row. Agent titles, workspace names, and cwd are not part of it.
func displayLabel(s *snapshot, id, stored string) string {
	var p *paneRec
	for i := range s.Panes {
		if s.Panes[i].PaneID == id {
			p = &s.Panes[i]
			break
		}
	}
	if p == nil {
		if stored != "" {
			return stored
		}
		return id
	}
	for _, t := range s.Tabs {
		if t.TabID == p.TabID {
			if name := strings.TrimSpace(t.Label); name != "" && name != "1" {
				return name
			}
		}
	}
	if name := paneName(p, stored); name != "" {
		return name
	}
	for _, t := range s.Tabs {
		if t.TabID == p.TabID {
			if name := strings.TrimSpace(t.Label); name != "" {
				return name
			}
		}
	}
	return id
}

type tabLayoutInfo struct {
	MainPaneID    string
	FocusedPaneID string
	SubpaneIDs    []string
	Positions     map[string]string // paneID -> "right" / "bottom" / "bottom-right" / "split"
}

func determineSubpanePos(mainRect, subRect rect) string {
	if subRect.Y > mainRect.Y && subRect.X > mainRect.X {
		return "bottom-right"
	}
	if subRect.Y < mainRect.Y && subRect.X < mainRect.X {
		return "top-left"
	}
	if subRect.Y > mainRect.Y {
		return "bottom"
	}
	if subRect.Y < mainRect.Y {
		return "top"
	}
	if subRect.X > mainRect.X {
		return "right"
	}
	if subRect.X < mainRect.X {
		return "left"
	}
	return "split"
}

func detectTabPaneLayouts(s *snapshot, stores ...*store) map[string]*tabLayoutInfo {
	res := map[string]*tabLayoutInfo{}
	if s == nil {
		return res
	}
	var st *store
	if len(stores) > 0 {
		st = stores[0]
	}
	// 1. From layouts: accurate geometry (X, Y)
	for _, l := range s.Layouts {
		var valid []layoutPane
		for _, lp := range l.Panes {
			if !isFloaxScratch(s, lp.PaneID) {
				valid = append(valid, lp)
			}
		}
		if len(valid) == 0 {
			continue
		}

		// Select the pane the operator actually used in this tab:
		// 1. Pane with highest st.Panes[pid].Last (most recently accessed by operator).
		// 2. Focused pane in Herdr for this tab (l.FocusedPaneID).
		// 3. Fall back to top-left pane by geometry (min Y, then min X).
		var main layoutPane
		bestLast := int64(0)
		for _, lp := range valid {
			if st != nil {
				if ps := st.Panes[lp.PaneID]; ps != nil && ps.Last > bestLast {
					bestLast = ps.Last
					main = lp
				}
			}
		}
		if bestLast == 0 {
			foundFocused := false
			if l.FocusedPaneID != "" {
				for _, lp := range valid {
					if lp.PaneID == l.FocusedPaneID {
						main = lp
						foundFocused = true
						break
					}
				}
			}
			if !foundFocused {
				sort.Slice(valid, func(i, j int) bool {
					if valid[i].Rect.Y != valid[j].Rect.Y {
						return valid[i].Rect.Y < valid[j].Rect.Y
					}
					return valid[i].Rect.X < valid[j].Rect.X
				})
				main = valid[0]
			}
		}

		info := &tabLayoutInfo{
			MainPaneID:    main.PaneID,
			FocusedPaneID: l.FocusedPaneID,
			Positions:     map[string]string{},
		}
		var subs []layoutPane
		for _, lp := range valid {
			if lp.PaneID != main.PaneID {
				subs = append(subs, lp)
			}
		}
		sort.Slice(subs, func(i, j int) bool {
			if subs[i].Rect.Y != subs[j].Rect.Y {
				return subs[i].Rect.Y < subs[j].Rect.Y
			}
			return subs[i].Rect.X < subs[j].Rect.X
		})
		for _, sub := range subs {
			info.SubpaneIDs = append(info.SubpaneIDs, sub.PaneID)
			info.Positions[sub.PaneID] = determineSubpanePos(main.Rect, sub.Rect)
		}
		res[l.TabID] = info
	}
	// 2. Fallback for tabs without layout entries
	panesByTab := map[string][]string{}
	for _, p := range s.Panes {
		if !isFloaxScratch(s, p.PaneID) && p.TabID != "" {
			panesByTab[p.TabID] = append(panesByTab[p.TabID], p.PaneID)
		}
	}
	for tid, pids := range panesByTab {
		if res[tid] == nil && len(pids) > 0 {
			var mainID string
			bestLast := int64(0)
			for _, pid := range pids {
				if st != nil {
					if ps := st.Panes[pid]; ps != nil && ps.Last > bestLast {
						bestLast = ps.Last
						mainID = pid
					}
				}
			}
			if mainID == "" {
				mainID = pids[0]
			}
			info := &tabLayoutInfo{
				MainPaneID: mainID,
				Positions:  map[string]string{},
			}
			for _, subID := range pids {
				if subID != mainID {
					info.SubpaneIDs = append(info.SubpaneIDs, subID)
					info.Positions[subID] = "split"
				}
			}
			res[tid] = info
		}
	}
	return res
}

func subpaneDisplayLabel(s *snapshot, p paneRec, stored, pos string) string {
	name := paneName(&p, stored)
	shortID := p.PaneID
	if idx := strings.LastIndex(p.PaneID, ":"); idx >= 0 {
		shortID = p.PaneID[idx+1:]
	}
	mainIdent := shortID
	if name != "" {
		mainIdent = name
	}
	var parts []string
	parts = append(parts, mainIdent)
	if p.Agent != "" && p.Agent != "unknown" && p.Agent != "none" {
		parts = append(parts, p.Agent)
	}
	if pos != "" && pos != "split" {
		parts = append(parts, "("+pos+")")
	}
	return strings.Join(parts, " · ")
}

func collectRows(s *snapshot, st *store) []row {
	statusOf := map[string]string{}
	for _, p := range s.Panes {
		statusOf[p.PaneID] = p.AgentStatus
	}
	live := map[string]bool{}
	for _, p := range s.Panes {
		live[p.PaneID] = true
	}
	seen := map[string]bool{}
	var ids []string
	addID := func(id string) {
		if id == "" || seen[id] || !live[id] {
			return
		}
		if isFloaxScratch(s, id) {
			return
		}
		seen[id] = true
		ids = append(ids, id)
	}
	for _, id := range st.Favorites {
		addID(id)
	}
	paneKeys := make([]string, 0, len(st.Panes))
	for id := range st.Panes {
		paneKeys = append(paneKeys, id)
	}
	sort.Strings(paneKeys)
	for _, id := range paneKeys {
		addID(id)
	}
	for _, p := range s.Panes {
		addID(p.PaneID)
	}
	layouts := detectTabPaneLayouts(s, st)
	paneByID := map[string]*paneRec{}
	for i := range s.Panes {
		paneByID[s.Panes[i].PaneID] = &s.Panes[i]
	}
	var out []row
	for _, id := range ids {
		ps := st.Panes[id]
		label := ""
		if ps != nil {
			label = ps.Label
		}
		label = displayLabel(s, id, label)
		var visits, last, agentAt, remindAt, doneAt int64
		var note, doneState, snoozeMode, snoozeState string
		var manualBlocked, done, prioritySet bool
		var priority int
		if ps != nil {
			visits, last, agentAt = ps.Visits, ps.Last, ps.AgentAt
			note = ps.Note
			manualBlocked = ps.ManualBlocked
			remindAt = ps.RemindAt
			done = ps.Done
			doneAt = ps.DoneAt
			doneState = ps.DoneState
			snoozeMode = ps.SnoozeMode
			snoozeState = ps.SnoozeState
			priority = ps.Priority
			prioritySet = ps.PrioritySet
		}
		status := statusOf[id]
		if manualBlocked {
			status = "blocked"
		}
		agent, cwd, ws, wsLabel := "", "", "", ""
		tabID := ""
		if p := paneByID[id]; p != nil {
			ws = p.WorkspaceID
			agent = p.Agent
			cwd = p.CWD
			if cwd == "" {
				cwd = p.ForegroundCWD
			}
			tabID = p.TabID
		}
		for _, w := range s.Workspaces {
			if w.WorkspaceID == ws {
				wsLabel = w.Label
				break
			}
		}

		isSubpane := false
		parentPaneID := ""
		subpaneCount := 0
		var subpaneIDs []string
		subpanePos := ""
		pName := ""
		isActiveInTab := false
		activeIdent := ""
		if p := paneByID[id]; p != nil {
			stored := ""
			if ps != nil {
				stored = ps.Label
			}
			pName = paneName(p, stored)
		}

		if tabID != "" {
			if info := layouts[tabID]; info != nil && len(info.SubpaneIDs) > 0 {
				if id == info.MainPaneID {
					subpaneCount = len(info.SubpaneIDs)
					subpaneIDs = info.SubpaneIDs
					isActiveInTab = true
					// Aggregate visits, latest access, and agent activity across all subpanes in this tab
					// so the collapsed tab root row represents the entire tab rather than a single split.
					for _, subID := range info.SubpaneIDs {
						if subPS := st.Panes[subID]; subPS != nil {
							visits += subPS.Visits
							if subPS.Last > last {
								last = subPS.Last
							}
							if subPS.AgentAt > agentAt {
								agentAt = subPS.AgentAt
							}
						}
					}
					activeP := paneByID[info.MainPaneID]
					activeName := paneName(activeP, "")
					if activeName != "" && activeName != label {
						activeIdent = activeName
					} else {
						shortID := info.MainPaneID
						if idx := strings.LastIndex(info.MainPaneID, ":"); idx >= 0 {
							shortID = info.MainPaneID[idx+1:]
						}
						activeIdent = shortID
					}
				} else {
					isSubpane = true
					parentPaneID = info.MainPaneID
					subpanePos = info.Positions[id]
					if p := paneByID[id]; p != nil {
						stored := ""
						if ps != nil {
							stored = ps.Label
						}
						label = subpaneDisplayLabel(s, *p, stored, subpanePos)
					}
					if info.FocusedPaneID == id {
						isActiveInTab = true
					}
				}
			}
		}

		out = append(out, row{
			PaneID: id, TabID: tabID, WorkspaceID: ws, Workspace: wsLabel,
			Agent: agent, CWD: cwd, Label: label, Note: note,
			Visits: visits, Last: last, AgentAt: agentAt, Status: status,
			Fav: st.isFavorite(id), ManualBlocked: manualBlocked,
			RemindAt: remindAt, Done: done, DoneAt: doneAt, DoneState: doneState,
			SnoozeMode: snoozeMode, SnoozeState: snoozeState,
			Priority: priority, PrioritySet: prioritySet,
			IsSubpane: isSubpane, ParentPaneID: parentPaneID,
			SubpaneCount: subpaneCount, SubpaneIDs: subpaneIDs, SubpanePos: subpanePos,
			PaneName:      pName,
			IsActiveInTab: isActiveInTab, ActivePaneIdent: activeIdent,
		})
	}

	// Aggregate subpane state into main panes so collapsed tabs reflect if
	// any subpane is working, blocked, or recently finished.
	subpanesByParent := map[string][]row{}
	for _, r := range out {
		if r.IsSubpane && r.ParentPaneID != "" {
			subpanesByParent[r.ParentPaneID] = append(subpanesByParent[r.ParentPaneID], r)
		}
	}
	for i := range out {
		if !out[i].IsSubpane && out[i].SubpaneCount > 0 {
			subs := subpanesByParent[out[i].PaneID]
			for _, sub := range subs {
				if sub.Last > out[i].Last {
					out[i].Last = sub.Last
				}
				if sub.AgentAt > out[i].AgentAt {
					out[i].AgentAt = sub.AgentAt
				}
				if sub.Fav {
					out[i].Fav = true
				}
				if sub.ManualBlocked {
					out[i].ManualBlocked = true
				}
				if sub.RemindAt > 0 && (out[i].RemindAt == 0 || sub.RemindAt < out[i].RemindAt) {
					out[i].RemindAt = sub.RemindAt
				}
				subSW := statusWord(sub.Status)
				mainSW := statusWord(out[i].Status)
				if subSW == "working" {
					out[i].Status = sub.Status
				} else if subSW == "blocked" && mainSW != "working" {
					out[i].Status = sub.Status
				} else if subSW == "done" && mainSW != "working" && mainSW != "blocked" {
					out[i].Status = sub.Status
				}
			}
		}
	}

	return out
}

func canonicalSort(sort, dir string) string {
	switch sort {
	case "newest", "oldest", "most", "least", "agent-newest", "agent-oldest":
		return sort
	case "times":
		if dir == "asc" {
			return "least"
		}
		return "most"
	default:
		if dir == "asc" {
			return "oldest"
		}
		return "newest"
	}
}

func sortBy(list []row, how string) {
	how = canonicalSort(how, "")
	byTimes := how == "most" || how == "least"
	byAgent := how == "agent-newest" || how == "agent-oldest"
	desc := how == "newest" || how == "most" || how == "agent-newest"
	sort.SliceStable(list, func(i, j int) bool {
		if byTimes && list[i].Visits != list[j].Visits {
			if desc {
				return list[i].Visits > list[j].Visits
			}
			return list[i].Visits < list[j].Visits
		}
		if byAgent {
			// Unopened panes (Last == 0 && Visits == 0) must sink below any opened pane
			unopenedI := list[i].Last == 0 && list[i].Visits == 0
			unopenedJ := list[j].Last == 0 && list[j].Visits == 0
			if unopenedI != unopenedJ {
				return !unopenedI
			}
			// In agent-newest, sink panes with no recorded agent activity to bottom
			if how == "agent-newest" && (list[i].AgentAt == 0 || list[j].AgentAt == 0) {
				if list[i].AgentAt != list[j].AgentAt {
					return list[i].AgentAt > list[j].AgentAt
				}
			} else if list[i].AgentAt != list[j].AgentAt {
				if desc {
					return list[i].AgentAt > list[j].AgentAt
				}
				return list[i].AgentAt < list[j].AgentAt
			}
			// Tie-break agent sorting by operator viewed recency
			if list[i].Last != list[j].Last {
				return list[i].Last > list[j].Last
			}
		}
		if !byTimes && !byAgent && list[i].Last != list[j].Last {
			if desc {
				return list[i].Last > list[j].Last
			}
			return list[i].Last < list[j].Last
		}
		return strings.ToLower(list[i].Label) < strings.ToLower(list[j].Label)
	})
}

func rowAllowed(r row, ct customTab, here string) bool {
	switch ct.Only {
	case "favorites":
		if !r.Fav {
			return false
		}
	}
	if ct.Where == "here" && (here == "" || r.WorkspaceID != here) {
		return false
	}
	// Recent tab: only include panes the operator has actually visited (Last > 0)
	if (ct.Sort == "last" || ct.Sort == "newest") && r.Last == 0 {
		return false
	}
	// Most used tab: only include panes the operator has actually visited (Visits > 0)
	if (ct.Sort == "times" || ct.Sort == "most") && r.Visits == 0 {
		return false
	}
	return true
}

func inInbox(r row, now int64) bool {
	if r.ManualBlocked {
		return true
	}
	if r.RemindAt > now {
		// "if no reply" snoozes break early when the agent does something new.
		if r.SnoozeMode != "regardless" && activityChanged(statusWord(r.Status), r.SnoozeState) {
			return true
		}
		return false
	}
	if r.RemindAt > 0 && r.RemindAt <= now {
		return true
	}
	sw := statusWord(r.Status)
	if !r.Done {
		// Only threads the operator has visited, threads with notes, or blocked threads enter Inbox
		return r.Last > 0 || r.Note != "" || sw == "blocked" || (sw == "done" && (r.Last > 0 || r.Visits > 0))
	}
	// Done is not mute. New agent activity brings the thread back.
	return activityChanged(sw, r.DoneState)
}

func inboxBucket(r row, now int64) int {
	if r.ManualBlocked || (r.RemindAt > 0 && r.RemindAt <= now) || statusWord(r.Status) == "blocked" {
		return 0
	}
	if statusWord(r.Status) == "done" {
		return 1
	}
	return 2
}

func sortInbox(list []row, now int64) {
	sort.SliceStable(list, func(i, j int) bool {
		bi, bj := inboxBucket(list[i], now), inboxBucket(list[j], now)
		if bi != bj {
			return bi < bj
		}
		if list[i].Last != list[j].Last {
			return list[i].Last > list[j].Last
		}
		return strings.ToLower(list[i].Label) < strings.ToLower(list[j].Label)
	})
}

func syncInboxRows(all []row, st *store, now int64) []row {
	byID := make(map[string]row, len(all))
	for _, r := range all {
		byID[r.PaneID] = r
		ps := st.ensurePane(r.PaneID)
		if r.RemindAt > now && !r.ManualBlocked {
			if ps.SnoozeMode != "regardless" && activityChanged(statusWord(r.Status), ps.SnoozeState) {
				// New agent activity cancels an "if no reply" snooze right away.
				ps.RemindAt = 0
				ps.SnoozeMode = ""
				ps.SnoozeState = ""
				r.RemindAt = 0
				byID[r.PaneID] = r
			} else {
				ps.InInbox = false
				continue
			}
		}
		if ps.InInbox {
			if r.Done != ps.Done {
				r.Done = ps.Done
				byID[r.PaneID] = r
			}
			continue
		}
		if inInbox(r, now) {
			ps.InInbox = true
			ps.Done = false
			r.Done = false
			byID[r.PaneID] = r
		}
	}
	seen := map[string]bool{}
	var orderedIDs []string
	for _, id := range st.InboxOrder {
		if _, ok := byID[id]; !ok || seen[id] {
			continue
		}
		if ps := st.Panes[id]; ps != nil && ps.InInbox {
			seen[id] = true
			orderedIDs = append(orderedIDs, id)
		}
	}
	var added []row
	for _, r := range all {
		if seen[r.PaneID] {
			continue
		}
		if ps := st.Panes[r.PaneID]; ps != nil && ps.InInbox {
			seen[r.PaneID] = true
			added = append(added, r)
		}
	}
	// Rank new arrivals by Jev score and/or human P0-P4 pins. Rows already in
	// the queue keep their order, so e archives one row and does not shuffle the rest.
	useScore := st.jevOn()
	if !useScore {
		for _, r := range added {
			if r.PrioritySet {
				useScore = true
				break
			}
		}
	}
	if useScore {
		st.jevSortDesc(added, now)
		front := make([]string, 0, len(added)+len(orderedIDs))
		for _, r := range added {
			front = append(front, r.PaneID)
		}
		orderedIDs = append(front, orderedIDs...)
	} else {
		sortInbox(added, now)
		for _, r := range added {
			orderedIDs = append(orderedIDs, r.PaneID)
		}
	}
	// An overdue reminder rises to the top. The other rows keep their order.
	orderedIDs = promoteOverdue(orderedIDs, byID, now)
	st.InboxOrder = orderedIDs
	out := make([]row, 0, len(orderedIDs))
	for _, id := range orderedIDs {
		out = append(out, byID[id])
	}
	return out
}

func promoteOverdue(ids []string, byID map[string]row, now int64) []string {
	var due, rest []string
	for _, id := range ids {
		r := byID[id]
		if r.RemindAt > 0 && r.RemindAt <= now {
			due = append(due, id)
		} else {
			rest = append(rest, id)
		}
	}
	sort.SliceStable(due, func(i, j int) bool {
		return byID[due[i]].RemindAt < byID[due[j]].RemindAt
	})
	return append(due, rest...)
}

func (s *store) removeFromInbox(id string) {
	if ps := s.Panes[id]; ps != nil {
		ps.InInbox = false
	}
	out := s.InboxOrder[:0]
	for _, existing := range s.InboxOrder {
		if existing != id {
			out = append(out, existing)
		}
	}
	s.InboxOrder = out
}

// addToInbox puts a pane back into the queue at the end, so a returning thread
// never displaces the thread the captain is reviewing.
func (s *store) addToInbox(id string) {
	for _, existing := range s.InboxOrder {
		if existing == id {
			return
		}
	}
	if ps := s.Panes[id]; ps != nil {
		ps.InInbox = true
	}
	s.InboxOrder = append(s.InboxOrder, id)
}

func assembleTreeRows(roots []row, all []row, st *store, query string) []row {
	subpanesByParent := map[string][]row{}
	for _, r := range all {
		if r.IsSubpane && r.ParentPaneID != "" {
			subpanesByParent[r.ParentPaneID] = append(subpanesByParent[r.ParentPaneID], r)
		}
	}

	q := strings.TrimSpace(query)
	var out []row
	for _, root := range roots {
		subs := subpanesByParent[root.PaneID]
		anySubMatches := false
		if q != "" {
			for _, sub := range subs {
				if rowMatches(sub, q) {
					anySubMatches = true
					break
				}
			}
		}
		expanded := st.isExpanded(root.PaneID) || (q != "" && anySubMatches)
		root.Expanded = expanded
		out = append(out, root)
		if expanded && len(subs) > 0 {
			for i, sub := range subs {
				if i == len(subs)-1 {
					sub.TreeBranch = "└─ "
				} else {
					sub.TreeBranch = "├─ "
				}
				out = append(out, sub)
			}
		}
	}
	return out
}

func rowsFor(s *snapshot, st *store, v view, mode int, query ...string) []row {
	all := collectRows(s, st)
	now := time.Now().Unix()
	var roots []row
	for _, r := range all {
		if !r.IsSubpane {
			roots = append(roots, r)
		}
	}
	var sortedRoots []row
	if v.Kind == "inbox" {
		sortedRoots = inboxVisible(syncInboxRows(roots, st, now))
	} else {
		sortedRoots = rowsForInner(roots, s, st, v, mode, now)
	}
	q := ""
	if len(query) > 0 {
		q = query[0]
	}
	return assembleTreeRows(sortedRoots, all, st, q)
}

// triageVisible drops rows done by e. A snoozed row keeps its badge and stays
// until its reminder is due.
func triageVisible(list []row) []row {
	out := make([]row, 0, len(list))
	for _, r := range list {
		if !r.Done || r.RemindAt > 0 {
			out = append(out, r)
		}
	}
	return out
}

// inboxVisible drops rows marked done. The active pane stays in the inbox
// queue so jumping between threads never shifts or hides rows.
func inboxVisible(list []row) []row {
	out := make([]row, 0, len(list))
	for _, r := range list {
		if r.Done && r.RemindAt <= 0 {
			continue
		}
		out = append(out, r)
	}
	return out
}

func rowsForInner(all []row, s *snapshot, st *store, v view, mode int, now int64) []row {
	switch v.Kind {
	case "inbox":
		return syncInboxRows(all, st, now)
	case "later":
		var later []row
		for _, r := range all {
			if r.RemindAt > 0 {
				later = append(later, r)
			}
		}
		sort.SliceStable(later, func(i, j int) bool {
			if later[i].RemindAt != later[j].RemindAt {
				return later[i].RemindAt < later[j].RemindAt
			}
			return later[i].PaneID < later[j].PaneID
		})
		return later
	case "favorites":
		var list []row
		for _, r := range all {
			if r.Fav {
				list = append(list, r)
			}
		}
		how := sortHow(mode, "starred")
		if how == "starred" {
			order := map[string]int{}
			for i, id := range st.Favorites {
				order[id] = i
			}
			sort.SliceStable(list, func(i, j int) bool {
				return order[list[i].PaneID] < order[list[j].PaneID]
			})
			return list
		}
		sortBy(list, how)
		return list
	case "custom":
		ct := st.Tabs[v.Idx]
		var list []row
		for _, r := range all {
			if !rowAllowed(r, ct, s.FocusedWorkspace) {
				continue
			}
			list = append(list, r)
		}
		how := canonicalSort(ct.Sort, ct.Dir)
		if mode != sortDefault {
			how = sortHow(mode, how)
		}
		sortBy(list, how)
		if ct.Limit > 0 && len(list) > ct.Limit {
			list = list[:ct.Limit]
		}
		return list
	default:
		list := append([]row(nil), all...)
		sortBy(list, sortHow(mode, "newest"))
		return list
	}
}

func sortHow(mode int, fallback string) string {
	switch mode {
	case sortNewest:
		return "newest"
	case sortAgentNewest:
		return "agent-newest"
	case sortAgentOldest:
		return "agent-oldest"
	case sortOldest:
		return "oldest"
	case sortMost:
		return "most"
	case sortLeast:
		return "least"
	default:
		return fallback
	}
}

func sortLabel(how string) string {
	switch canonicalSort(how, "") {
	case "oldest":
		return "Viewed oldest"
	case "most":
		return "Most used"
	case "least":
		return "Least used"
	case "agent-newest":
		return "Agent recent"
	case "agent-oldest":
		return "Agent quiet"
	default:
		return "Viewed recent"
	}
}

func activeSortLabel(st *store, v view, mode int) string {
	if v.Kind == "inbox" {
		return ""
	}
	if mode != sortDefault {
		return sortLabel(sortHow(mode, "newest"))
	}
	if v.Kind == "custom" && v.Idx >= 0 && v.Idx < len(st.Tabs) {
		return sortLabel(canonicalSort(st.Tabs[v.Idx].Sort, st.Tabs[v.Idx].Dir))
	}
	switch v.Kind {
	case "favorites":
		return "Starred"
	default:
		return "Viewed recent"
	}
}

// browseVisibleLines computes the exact number of visible pane rows that fit
// in the frame given terminal height and whether the footer shelf is displayed.
func browseVisibleLines(h int, hasFooterShelf bool) int {
	maxLines := h
	if h > 6 {
		maxLines = h - 1
	}
	headerN := 5 // tab bar (1), search bar (1), rule (1), column headers (1), rule (1)
	footerN := 3 // rule (1), primary hints (1), secondary hints (1)
	if hasFooterShelf {
		footerN++ // note preview / status message shelf (1)
	}
	vis := maxLines - headerN - footerN
	if vis < 1 {
		vis = 1
	}
	return vis
}

// browseWindowOffset computes the window start offset keeping the selection visible.
func browseWindowOffset(sel, scrollOffset, total, h int, hasFooterShelf bool) int {
	visible := browseVisibleLines(h, hasFooterShelf)
	start := scrollOffset
	if sel < start {
		start = sel
	}
	if sel >= start+visible {
		start = sel - visible + 1
	}
	if start < 0 {
		start = 0
	}
	if maxStart := max(0, total-visible); start > maxStart {
		start = maxStart
	}
	return start
}

func helpVisibleLines(h int) int {
	maxLines := h
	if h > 6 {
		maxLines = h - 1
	}
	headerN := 3 // title (1), search field / hint (1), rule (1)
	footerN := 2 // rule (1), footer hint (1)
	vis := maxLines - headerN - footerN
	if vis < 1 {
		vis = 1
	}
	return vis
}

func helpWindowOffset(sel, scrollOffset, total, h int) int {
	visible := helpVisibleLines(h)
	start := scrollOffset
	if sel < start {
		start = sel
	}
	if sel >= start+visible {
		start = sel - visible + 1
	}
	if start < 0 {
		start = 0
	}
	if maxStart := max(0, total-visible); start > maxStart {
		start = maxStart
	}
	return start
}

func jevVisibleLines(h int, inboxTopLen int) int {
	maxLines := h
	if h > 6 {
		maxLines = h - 1
	}
	headerN := 4 // tab bar (1), rule (1), title/count (1), rule (1)
	footerN := 2 // rule (1), footer hint (1)
	previewN := 0
	if maxLines >= 26 && inboxTopLen > 0 {
		previewN = 2 + minInt(3, inboxTopLen)
	}
	visible := maxLines - headerN - footerN - previewN
	if visible < 3 {
		visible = 3
	}
	return visible
}

func jevWindowOffset(sel, scrollOffset, total, h, inboxTopLen int) int {
	visible := jevVisibleLines(h, inboxTopLen)
	start := scrollOffset
	if sel < start {
		start = sel
	}
	if sel >= start+visible {
		start = sel - visible + 1
	}
	if start < 0 {
		start = 0
	}
	if maxStart := max(0, total-visible); start > maxStart {
		start = maxStart
	}
	return start
}

// listColHeader names the list columns: name, agent activity (Herdr status + duration + radar),
// and visited (operator last access) or visits (for Most used).
func listColHeader(width int, metricKind string) string {
	narrow := width < 80
	starW, dotW, priW := 2, 2, 3
	actW := 24
	visW := 14
	if width >= 95 {
		visW = 20
	} else if narrow {
		actW = 14
		visW = 10
	}
	labelW := width - starW - dotW - priW - actW - visW
	if labelW < 4 {
		labelW = 4
	}

	name := pad(clip("name", labelW), labelW)

	actTitle := "agent activity"
	visTitle := "visited"
	switch metricKind {
	case "agent-newest":
		actTitle = "agent activity ▼"
	case "agent-oldest":
		actTitle = "agent activity ▲"
	case "newest", "last":
		visTitle = "visited ▼"
	case "oldest":
		visTitle = "visited ▲"
	case "most", "times":
		visTitle = "visits ▼"
	case "least":
		visTitle = "visits ▲"
	}

	act := pad(clip(actTitle, actW), actW)
	vis := pad(clip(visTitle, visW), visW)

	// In data rows: starCell (2) + dotCell (2) + priCell (3) = 7 columns before labelCell
	prefix := strings.Repeat(" ", starW+dotW+priW)
	return keyOverlay + prefix + name + act + vis + keyReset
}

func agentActivityCell(r row, width int, selected bool, now int64) string {
	narrow := width < 80
	actW := 24
	if narrow {
		actW = 14
	}

	if r.Done && !r.ManualBlocked {
		mark := "✓ done"
		if selected {
			return pad(mark, actW)
		}
		return pad(keyStGood+mark+keyReset, actW)
	}

	sw := statusWord(r.Status)
	_, scol := statusMark(r.Status)

	d := int64(0)
	stamp := r.AgentAt
	if sw == "done" && r.DoneAt > 0 {
		stamp = r.DoneAt
	}
	if stamp > 0 && now >= stamp {
		d = now - stamp
	}

	plain := ""
	color := scol
	switch sw {
	case "working":
		if d > 0 {
			plain = fmt.Sprintf("working %s", durationPhrase(d))
		} else {
			plain = "working"
		}
	case "done":
		if d > 0 {
			dur := durationPhrase(d)
			if !narrow && d > 2*3600 && (r.Last == 0 || r.Last < stamp) {
				plain = fmt.Sprintf("done %s ago (radar)", dur)
			} else {
				plain = fmt.Sprintf("done %s ago", dur)
			}
		} else {
			plain = "done"
		}
	case "blocked":
		if d > 0 {
			plain = fmt.Sprintf("blocked (%s)", durationPhrase(d))
		} else {
			plain = "blocked"
		}
	case "idle":
		if d > 3600 && !narrow {
			plain = fmt.Sprintf("idle %s", durationPhrase(d))
		} else {
			plain = "idle"
		}
	default:
		plain = "unknown"
		color = keyOverlay
	}

	clipped := clip(plain, actW)
	if selected {
		return pad(clipped, actW)
	}
	return pad(color+clipped+keyReset, actW)
}

func visitedCell(r row, width int, selected bool, now int64, metricKind string) string {
	narrow := width < 80
	isVisits := metricKind == "most" || metricKind == "least" || metricKind == "times"
	visW := 14
	if width >= 95 {
		visW = 20
	} else if narrow {
		visW = 10
	}

	plain := ""
	if isVisits {
		// Most used tab: lead with visit count!
		times := "once"
		switch {
		case r.Visits == 0:
			times = "never"
		case r.Visits > 1:
			times = fmt.Sprintf("%d visits", r.Visits)
		default:
			times = "1 visit"
		}
		if r.Last > 0 && width >= 95 {
			d := now - r.Last
			plain = fmt.Sprintf("%s (%s ago)", times, durationPhrase(d))
		} else {
			plain = times
		}
	} else {
		// Recent / default tabs: show visit time (recency) and visit count on wide screens!
		if r.Last == 0 {
			plain = "unopened"
		} else if now >= r.Last {
			d := now - r.Last
			phrase := durationPhrase(d) + " ago"
			if r.Visits > 0 && width >= 95 {
				plain = fmt.Sprintf("%s (%dx)", phrase, r.Visits)
			} else {
				plain = phrase
			}
		} else {
			plain = "just now"
		}
	}

	clipped := clip(plain, visW)
	if selected {
		return pad(clipped, visW)
	}
	return pad(keyOverlay+clipped+keyReset, visW)
}

func durationPhrase(d int64) string {
	switch {
	case d < 60:
		return fmt.Sprintf("%ds", d)
	case d < 3600:
		return fmt.Sprintf("%dm", d/60)
	case d < 86400:
		return fmt.Sprintf("%dh", d/3600)
	default:
		return fmt.Sprintf("%dd", d/86400)
	}
}

func metricText(r row, width int, kind string) string {
	viewed := "—"
	if r.Last > 0 {
		viewed = ago(r.Last)
	}
	agent := "—"
	if r.AgentAt > 0 {
		agent = ago(r.AgentAt)
	}
	times := "once"
	switch {
	case r.Visits == 0:
		times = "unviewed"
	case r.Visits > 1:
		times = fmt.Sprintf("%d times", r.Visits)
	}
	if width < 72 {
		switch kind {
		case "agent-newest", "agent-oldest":
			return "a " + agent
		case "most", "least", "times":
			return times
		default:
			return "v " + viewed
		}
	}
	if width < 96 {
		return "v " + viewed + " · a " + agent
	}
	if r.Visits == 0 {
		return "unviewed · a " + agent
	}
	return times + " · v " + viewed + " · a " + agent
}

// priorityColor returns the beads-tui P0..P4 color ramp.
func priorityColor(p int) string {
	switch p {
	case 0:
		return keyPri0
	case 1:
		return keyPri1
	case 2:
		return keyPri2
	case 3:
		return keyPri3
	default:
		return keyPri4
	}
}

// formatPriorityBadge matches beads-tui formatPriority: coloured "P0".."P4".
// P0 is bold red. Unset returns empty so the row keeps only the status dot.
func formatPriorityBadge(r row) string {
	if !r.PrioritySet {
		return ""
	}
	p := clampPriority(r.Priority)
	color := priorityColor(p)
	label := fmt.Sprintf("P%d", p)
	if p == 0 {
		return color + keyBold + label + keyReset
	}
	return color + label + keyReset
}

func priorityLabel(set bool, p int) string {
	if !set {
		return "-"
	}
	return fmt.Sprintf("P%d", clampPriority(p))
}

func priorityChoiceLabels() []string {
	// Plain P0..P4 like beads-tui. Row/chooser color carries the meaning.
	return []string{"-" /* unset */, "P0", "P1", "P2", "P3", "P4"}
}

// priorityChoiceIndex maps PrioritySet+Priority to the chooser index 0..5.
func priorityChoiceIndex(set bool, p int) int {
	if !set {
		return 0
	}
	if p < 0 {
		p = 0
	}
	if p > 4 {
		p = 4
	}
	return p + 1
}

// applyPriorityChoice writes chooser index 0..5 onto a paneStat.
func applyPriorityChoice(ps *paneStat, idx int) {
	if ps == nil {
		return
	}
	if idx <= 0 {
		ps.PrioritySet = false
		ps.Priority = 0
		return
	}
	if idx > 5 {
		idx = 5
	}
	ps.PrioritySet = true
	ps.Priority = idx - 1
}

func clampPriority(p int) int {
	if p < 0 {
		return 0
	}
	if p > 4 {
		return 4
	}
	return p
}

func ago(ts int64) string {
	if ts == 0 {
		return "never"
	}
	d := time.Since(time.Unix(ts, 0))
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// statusWord strips the brackets and unknown-ness of a row status.
func statusWord(status string) string {
	switch status {
	case "", "unknown":
		return ""
	case "blocked", "failed":
		return "blocked"
	case "working", "running", "fixing":
		return "working"
	case "done", "completed":
		return "done"
	case "idle", "paused":
		return "idle"
	default:
		return status
	}
}

// statusColor maps a status to the same colour vocabulary herdr's own
// status.go state_dot uses: red blocked, yellow working, teal done, green idle.
func statusColor(status string) string {
	switch statusWord(status) {
	case "blocked":
		return keyStBad
	case "working":
		return keyStBusy
	case "done":
		return keyStGood
	case "idle":
		return keyStFree
	default:
		return keyOverlay
	}
}

// statusMark is the prefix-k dot: filled for blocked, working, and done,
// open for idle, and a dim mark when the pane has no status.
func statusMark(status string) (string, string) {
	switch statusWord(status) {
	case "idle":
		return "○", statusColor(status)
	case "":
		return "·", keyOverlay
	default:
		return "●", statusColor(status)
	}
}

func sectionColor(section string) string {
	switch section {
	case "FAVORITES":
		return keySecFav
	case "RECENT":
		return keySecRec
	case "MOST USED":
		return keySecUsed
	default:
		return keyOverlay
	}
}

// modeChip is the small badge left of the prompt. It carries the same
// information as vim's -- INSERT -- bar, in one bracketed cell.
func modeChip(m vimline.Mode, pending rune, count int) string {
	label := "N"
	color := keyAccentFg
	switch {
	case pending == 'd' || pending == 'c' || pending == 'y':
		label = strings.ToUpper(string(pending))
		color = keyStBad
	case pending == 'f' || pending == 'F' || pending == 't' || pending == 'T':
		label = string(pending)
		color = keyStBusy
	case pending == 'r':
		label = "r"
		color = keyStBusy
	case m == vimline.ModeInsert:
		label = "I"
		color = keyStFree
	case m == vimline.ModeReplace:
		label = "R"
		color = keyStBusy
	}
	if count > 0 {
		label += " " + strconv.Itoa(count)
	}
	return keySurface + "[" + keyReset + color + keyBold + label + keyReset + keySurface + "]" + keyReset
}

// fieldItem pairs a rune with its cursor state.
type fieldItem struct {
	ch    rune
	isCur bool
}

// renderField paints an editing field with visible cursor cell, wrapping lines
// cleanly at word boundaries when width is exceeded so text never runs off the screen.
func renderField(fv vimline.View, width int) string {
	if width <= 0 {
		width = 80
	}
	effectiveWidth := width - 2
	if effectiveWidth < 20 {
		effectiveWidth = 20
	}

	if !fv.Focused {
		if fv.Text == "" {
			return keyOverlay + "  " + fv.Label + " " + keyReset + keyOverlay + "search panes" + keyReset
		}
		prefix := keyOverlay + "  " + fv.Label + " " + keyReset
		indent := "    "
		return wrapWordsPlain(fv.Text, prefix, indent, effectiveWidth)
	}

	prefix := modeChip(fv.Mode, fv.Pending, fv.Count) + keyAccentFg + keyBold + "  " + fv.Label + " " + keyReset
	prefixPlainLen := stringWidth(prefix)
	indent := "      "
	indentLen := stringWidth(indent)

	runes := []rune(fv.Text)
	cur := fv.Cursor
	total := len(runes)
	if cur >= total {
		total = cur + 1
	}

	var items []fieldItem
	for i := 0; i < total; i++ {
		ch := ' '
		if i < len(runes) {
			ch = runes[i]
		}
		isCur := (i == cur)
		if i == len(runes) && !isCur {
			continue
		}
		items = append(items, fieldItem{ch: ch, isCur: isCur})
	}

	type chunk struct {
		items   []fieldItem
		isSpace bool
	}
	var chunks []chunk
	idx := 0
	for idx < len(items) {
		start := idx
		isSp := items[idx].ch == ' '
		for idx < len(items) && (items[idx].ch == ' ') == isSp {
			idx++
		}
		chunks = append(chunks, chunk{items: items[start:idx], isSpace: isSp})
	}

	renderItems := func(its []fieldItem) string {
		var b strings.Builder
		for _, it := range its {
			if !it.isCur {
				b.WriteRune(it.ch)
				continue
			}
			switch fv.Mode {
			case vimline.ModeNormal:
				b.WriteString(keySelectBg + keySelectFg + string(it.ch) + keyReset)
			case vimline.ModeReplace:
				b.WriteString(keyStBusy + "\x1b[4m" + string(it.ch) + keyReset)
			default:
				b.WriteString(keyAccentFg + "\x1b[4m" + string(it.ch) + keyReset)
			}
		}
		return b.String()
	}

	var lines []string
	var curLineItems []fieldItem
	linePrefix := prefix
	curCol := prefixPlainLen
	isFirstChunk := true

	for _, chk := range chunks {
		chkLen := len(chk.items)
		// If chunk itself is longer than available line width, break by characters
		if !chk.isSpace && curCol+chkLen > effectiveWidth && chkLen > (effectiveWidth-indentLen) {
			for _, item := range chk.items {
				if curCol+1 > effectiveWidth && !isFirstChunk {
					lines = append(lines, linePrefix+renderItems(curLineItems))
					curLineItems = nil
					linePrefix = keyOverlay + indent + keyReset
					curCol = indentLen
				}
				curLineItems = append(curLineItems, item)
				curCol++
				isFirstChunk = false
			}
			continue
		}

		if curCol+chkLen > effectiveWidth && !isFirstChunk {
			if chk.isSpace {
				hasCur := false
				for _, it := range chk.items {
					if it.isCur {
						hasCur = true
						break
					}
				}
				if !hasCur {
					continue
				}
			}
			lines = append(lines, linePrefix+renderItems(curLineItems))
			curLineItems = append([]fieldItem(nil), chk.items...)
			linePrefix = keyOverlay + indent + keyReset
			curCol = indentLen + chkLen
		} else {
			curLineItems = append(curLineItems, chk.items...)
			curCol += chkLen
		}
		isFirstChunk = false
	}

	if len(curLineItems) > 0 || len(lines) == 0 {
		lines = append(lines, linePrefix+renderItems(curLineItems))
	}
	if fv.Pending != 0 && len(lines) > 0 {
		lines[len(lines)-1] += keyOverlay + "  " + string(fv.Pending) + keyReset
	}
	return strings.Join(lines, "\n")
}

func wrapWordsPlain(text, prefix, indent string, width int) string {
	words := strings.Fields(text)
	if len(words) == 0 {
		return prefix
	}
	var lines []string
	var curLine strings.Builder
	curLine.WriteString(prefix)
	curCol := stringWidth(prefix)

	for _, w := range words {
		wLen := stringWidth(w)
		if curCol+1+wLen > width && curLine.Len() > 0 {
			lines = append(lines, curLine.String())
			curLine.Reset()
			curLine.WriteString(indent)
			curCol = stringWidth(indent)
		}
		if curCol > stringWidth(indent) && curLine.Len() > 0 && curCol > stringWidth(prefix) {
			curLine.WriteString(" ")
			curCol++
		}
		curLine.WriteString(keyText + w + keyReset)
		curCol += wLen
	}
	if curLine.Len() > 0 {
		lines = append(lines, curLine.String())
	}
	return strings.Join(lines, "\n")
}

// hintFooter paints key names in accent and their hint words dim, the way the
// built-in goto footer does.
func hintFooter(pairs ...string) string {
	parts := make([]string, 0, (len(pairs)+1)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		parts = append(parts, keyAccentFg+pairs[i]+keyReset+keyOverlay+" "+pairs[i+1]+keyReset)
	}
	return strings.Join(parts, keyOverlay+"   "+keyReset)
}

// runeWidth returns the visual terminal column width of a rune.
// Matches POSIX wcwidth / Unicode East Asian Width standard:
// - 0 columns for combining marks, non-spacing runes, zero-width formatters.
// - 2 columns for CJK ideographs, fullwidth forms, and emoji symbols.
// - 1 column for standard ASCII and Latin/alphabetic characters.
func runeWidth(r rune) int {
	if r < 0x20 || (r >= 0x7f && r < 0xa0) {
		return 0
	}
	if r == 0x200b || r == 0x200c || r == 0x2060 || r == 0x2063 || r == 0xfeff {
		return 0
	}
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Mc, r) {
		return 0
	}
	if (r >= 0x1100 && r <= 0x115f) ||
		(r >= 0x2e80 && r <= 0xa4cf && r != 0x303f) ||
		(r >= 0xac00 && r <= 0xd7a3) ||
		(r >= 0xf900 && r <= 0xfaff) ||
		(r >= 0xfe10 && r <= 0xfe19) ||
		(r >= 0xfe30 && r <= 0xfe6f) ||
		(r >= 0xff01 && r <= 0xff60) ||
		(r >= 0xffe0 && r <= 0xffe6) ||
		(r >= 0x1f300 && r <= 0x1f9ff) ||
		(r >= 0x20000 && r <= 0x2fffd) ||
		(r >= 0x30000 && r <= 0x3fffd) {
		return 2
	}
	return 1
}

func stringWidth(s string) int {
	w := 0
	for _, r := range []rune(stripANSI(s)) {
		w += runeWidth(r)
	}
	return w
}

// fitLine clips a rendered line to w display columns without breaking an ANSI
// sequence, so a line can never wrap inside a narrow overlay pane.
func fitLine(s string, w int) string {
	rs := []rune(s)
	var out strings.Builder
	col := 0
	for i := 0; i < len(rs); i++ {
		if rs[i] == 0x1b {
			j := i
			for j < len(rs) && rs[j] != 'm' {
				j++
			}
			if j < len(rs) {
				out.WriteString(string(rs[i : j+1]))
				i = j
				continue
			}
			out.WriteString(string(rs[i:]))
			return out.String()
		}
		rw := runeWidth(rs[i])
		if col+rw > w {
			out.WriteString(keyReset)
			return out.String()
		}
		out.WriteRune(rs[i])
		col += rw
	}
	return out.String()
}

// helpEntry is one key binding and what it does.
type helpEntry struct {
	key  string
	desc string
}

func allHelpEntries() []helpEntry {
	return []helpEntry{
		{"enter / o", "focus / switch to selected pane directly"},
		{"j / k / arrows", "move one row, or N rows with a count (e.g. 3j)"},
		{"gg / G", "jump to first / last row, or row N with count (e.g. 5G, 10gg)"},
		{"H / M / L", "jump to top / middle / bottom of visible screen"},
		{"ctrl-d / ctrl-u", "scroll half-page down / up"},
		{"ctrl-f / ctrl-b", "scroll full-page down / up"},
		{"[ / ] / arrows", "switch between tabs (home-row brackets or arrow keys)"},
		{"g i / g l / g t / g r", "jump directly to Inbox, Later, Transcripts, Recent"},
		{"g f / g m / g a", "jump directly to Favorites, Most used, All"},
		{"space / tab", "expand or collapse subpane tree for multi-pane tabs"},
		{"e", "mark done. Leaves current list. z undoes"},
		{"z / u", "undo the last e, returning thread to queue"},
		{"i", "teach Jev: prefer, great-job review, demote, priority, features, and pane history audit trail"},
		{"space", "in teach: toggle the highlighted feature chip"},
		{"p", "set beads-style priority P0-P4 next to the status dot (or clear)"},
		{"J", "Jev dashboard: inspect and delete learned weights, see preview"},
		{"h", "set, change, or cancel a reminder"},
		{"n", "sticky note on selected thread, edited with vim keys"},
		{"!", "toggle manual blocked override on selected thread"},
		{"m", "mark or unmark favorite star (*)"},
		{"b w i d a", "filter status: blocked, working, idle, done, all"},
		{"/", "search tab names and sticky notes, with vim editing"},
		{"ctrl-n / ctrl-p / ctrl-k", "move selection while typing in search mode"},
		{"s", "cycle sort orders (Viewed recent, Agent recent, Agent quiet, Most used)"},
		{"t c / t r / t x", "create, revise, or delete a custom tab"},
		{"?", "open or close this searchable help overlay"},
		{"esc", "insert to normal, normal to browse, clears search, closes"},
		{"ctrl+c", "close from anywhere"},
		{"jj / esc", "leave insert mode in any text field"},
		{"w / b / e", "move by word forward / backward / end in text field"},
		{"0 / $", "jump to start / end of line in text field"},
		{"x / X", "delete character under / before cursor in text field"},
		{"r / s", "replace character / substitute in text field"},
		{"d / c / y", "delete, change, yank with motion in text field"},
		{"p / P", "paste after / before in text field"},
		{"u / ctrl+r", "undo / redo in text field"},
		{".", "repeat last edit in text field"},
	}
}

func filterHelpEntries(all []helpEntry, query string) []helpEntry {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return all
	}
	var out []helpEntry
	for _, kv := range all {
		if strings.Contains(strings.ToLower(kv.key), q) || strings.Contains(strings.ToLower(kv.desc), q) {
			out = append(out, kv)
		}
	}
	return out
}

// renderHelp draws the ? overlay with windowed scrolling so the highlighted
// selection is always visible and never cut off past the screen height.
func renderTranscript(width, height int, lines []string, sel int) string {
	sc := newScreen(width, height, 8)
	sc.emit(keyText + keyBold + "  Transcript" + keyReset + keyOverlay + "  j/k move   f fork   esc back" + keyReset)
	sc.rule()
	if len(lines) == 0 {
		sc.emit(keyOverlay + "  Empty transcript." + keyReset)
		return sc.done()
	}
	if sel < 0 {
		sel = 0
	}
	if sel >= len(lines) {
		sel = len(lines) - 1
	}
	visible := height - 4
	if visible < 1 {
		visible = 1
	}
	start := sel - visible/2
	if start < 0 {
		start = 0
	}
	end := start + visible
	if end > len(lines) {
		end = len(lines)
	}
	for i := start; i < end; i++ {
		line := lines[i]
		if i == sel {
			sc.emit(keySelectBg + keySelectFg + " " + line + keyReset)
		} else {
			sc.emit(" " + line)
		}
	}
	return sc.done()
}

func renderHelp(width, height int, fv vimline.View, sel, scrollOffset int) string {
	maxLines := height
	if height > 6 {
		maxLines = height - 1
	}
	sc := newScreen(width, maxLines, 8)
	entries := filterHelpEntries(allHelpEntries(), fv.Text)
	total := len(entries)
	if sel >= total {
		sel = max(0, total-1)
	}
	if sel < 0 {
		sel = 0
	}

	posStr := ""
	if total > 0 {
		posStr = fmt.Sprintf("  (%d/%d)", sel+1, total)
	}
	sc.emit(keyAccentFg + keyBold + "? " + keyReset + keyText + "Help" + keyReset + keyOverlay + posStr + keyReset)
	if fv.Text != "" || fv.Focused {
		sc.emit(renderField(fv, sc.width))
	} else {
		sc.emit(keyOverlay + "  / to search keys" + keyReset)
	}
	sc.rule()
	headerN := len(sc.lines)
	footerN := 2 // separator + footer hint line
	visible := maxLines - headerN - footerN
	if visible < 1 {
		visible = 1
	}

	start := scrollOffset
	if sel < start {
		start = sel
	}
	if sel >= start+visible {
		start = sel - visible + 1
	}
	if start < 0 {
		start = 0
	}
	if maxStart := max(0, total-visible); start > maxStart {
		start = maxStart
	}
	end := start + visible
	if end > total {
		end = total
	}

	for i := start; i < end; i++ {
		kv := entries[i]
		if i == sel {
			sc.emit(keySelectBg + keySelectFg + keyBold + pad("  "+pad(kv.key, 18)+"  "+kv.desc, sc.width) + keyReset)
		} else {
			sc.emit("  " + keyAccentFg + pad(kv.key, 18) + keyReset + keyText + kv.desc + keyReset)
		}
	}
	if total == 0 {
		sc.emit(keyOverlay + "  no keys match" + keyReset)
	}

	sc.rule()
	if fv.Focused {
		sc.emit(hintFooter("enter", "select", "↑↓", "move", "ctrl+u", "clear", "esc", "normal", "esc", "browse"))
	} else {
		sc.emit(hintFooter("j/k", "move", "/", "search", "esc", "close"))
	}
	return sc.done()
}

// filterRows narrows the frozen list to the query without changing its order.
type jevItem struct {
	feature string
	value   float64
	section string // "FIRST", "BURY", "PROJ", "RULE"
	ruleID  string
}

func jevSelectableItems(st *store) []jevItem {
	if st.Jev == nil || (len(st.Jev.Weights) == 0 && len(st.Jev.Rules) == 0) {
		return nil
	}
	allWeights := sortedJevWeights(st)
	var pos, neg, labels, rules []jevItem
	for _, w := range allWeights {
		if strings.HasPrefix(w.feature, "label:") {
			labels = append(labels, jevItem{feature: w.feature, value: w.value, section: "PROJ"})
		} else if w.value >= 0 {
			pos = append(pos, jevItem{feature: w.feature, value: w.value, section: "FIRST"})
		} else {
			neg = append(neg, jevItem{feature: w.feature, value: w.value, section: "BURY"})
		}
	}
	for _, rule := range st.Jev.Rules {
		rules = append(rules, jevItem{
			feature: rule.Text,
			value:   rule.Sign * rule.Delta,
			section: "RULE",
			ruleID:  rule.ID,
		})
	}
	var out []jevItem
	out = append(out, pos...)
	out = append(out, neg...)
	out = append(out, labels...)
	out = append(out, rules...)
	return out
}

// renderJev is the Jev dashboard. All learned weights are selectable and
// windowed so the highlighted row is always visible and never cut off by height.
func renderJev(width, height int, names []string, active int, items []jevItem, sel, scrollOffset int, totalExamples int, inboxTop []jevRowScore) string {
	maxLines := height
	if height > 6 {
		maxLines = height - 1
	}
	sc := newScreen(width, maxLines, 10)
	sc.header(names, active)

	total := len(items)
	if total == 0 {
		sc.emit(keyText + keyBold + "  Jev dashboard" + keyReset)
		sc.emit("")
		sc.emit(keyOverlay + "  Nothing learned yet." + keyReset)
		sc.emit(keyOverlay + "  Press i on a row. Check the features that matter." + keyReset)
		sc.emit(keyOverlay + "  Type the rule in that dialog, such as billing over docs." + keyReset)
		sc.rule()
		sc.emit(hintFooter("esc", "back"))
		return sc.done()
	}

	if sel >= total {
		sel = max(0, total-1)
	}
	if sel < 0 {
		sel = 0
	}

	sc.emit(keyText + keyBold + "  Jev dashboard" + keyReset + keyOverlay + fmt.Sprintf("  (%d/%d)", sel+1, total) + "  " + fmt.Sprintf("%d actions taught these", totalExamples) + keyReset)
	sc.rule()
	headerN := len(sc.lines)

	showPreview := maxLines >= 26 && len(inboxTop) > 0
	previewN := 0
	if showPreview {
		previewN = 2 + minInt(3, len(inboxTop))
	}
	footerN := 2 // rule + hintFooter
	visible := maxLines - headerN - footerN - previewN
	if visible < 3 {
		visible = 3
	}

	start := scrollOffset
	if sel < start {
		start = sel
	}
	if sel >= start+visible {
		start = sel - visible + 1
	}
	if start < 0 {
		start = 0
	}
	if maxStart := max(0, total-visible); start > maxStart {
		start = maxStart
	}
	end := start + visible
	if end > total {
		end = total
	}

	for i := start; i < end; i++ {
		item := items[i]
		sc.emit(jevItemLine(item, i == sel, sc.width))
	}

	if showPreview {
		sc.rule()
		sc.emit(keyAccentFg + keyBold + "  INBOX PREVIEW (why top threads rank first)" + keyReset)
		for _, r := range inboxTop[:minInt(3, len(inboxTop))] {
			score := fmt.Sprintf("%+.2f", r.score)
			color := keyStGood
			if r.score < 0 {
				color = keyStBad
			}
			sc.emit("  " + color + pad(score, 7) + keyReset + keyText + pad(r.label, 24) + keyReset + keyOverlay + r.reason + keyReset)
		}
	}

	sc.rule()
	sc.emit(hintFooter("enter", "clear one", "esc", "back"))
	return sc.done()
}

func jevItemLine(item jevItem, selected bool, width int) string {
	val := fmt.Sprintf("%+.2f", item.value)
	desc := featureDescription(item.feature)
	var tag string
	switch item.section {
	case "FIRST":
		tag = keyStGood + "[FIRST] " + keyReset
	case "BURY":
		tag = keyStBad + "[BURY]  " + keyReset
	case "RULE":
		tag = keyAccentFg + "[RULE]  " + keyReset
	default:
		tag = keyAccentFg + "[PROJ]  " + keyReset
	}
	if selected {
		plainTag := "[" + item.section + "] "
		bar := weightBarPlain(item.value, 14)
		return keySelectBg + keySelectFg + keyBold + pad("  "+val+" "+bar+"  "+plainTag+desc, width) + keyReset
	}
	color := keyStGood
	if item.value < 0 {
		color = keyStBad
	}
	return "  " + color + pad(val, 7) + keyReset + weightBar(item.value, 14) + "  " + tag + keyText + desc + keyReset
}

func weightBarPlain(value float64, width int) string {
	if width < 4 {
		return ""
	}
	filled := int(abs64(value) * float64(width-2))
	if filled > width-2 {
		filled = width - 2
	}
	var b strings.Builder
	for i := 0; i < width-2; i++ {
		if i < filled {
			b.WriteString("█")
		} else {
			b.WriteString("░")
		}
	}
	return b.String()
}

func weightBar(value float64, width int) string {
	if width < 4 {
		return ""
	}
	filled := int(abs64(value) * float64(width-2))
	if filled > width-2 {
		filled = width - 2
	}
	color := keyStGood
	if value < 0 {
		color = keyStBad
	}
	var b strings.Builder
	b.WriteString(color)
	for i := 0; i < width-2; i++ {
		if i < filled {
			b.WriteString("█")
		} else {
			b.WriteString("░")
		}
	}
	b.WriteString(keyReset)
	return b.String()
}

// featureDescription turns a feature key into what it means to a human.
func featureDescription(f string) string {
	kind, val, ok := strings.Cut(f, ":")
	if !ok {
		return f
	}
	switch kind {
	case "status":
		switch val {
		case "":
			return "no agent status"
		case "blocked":
			return "blocked agents (need your input)"
		case "working":
			return "working agents (running now)"
		case "done":
			return "finished agents (check results)"
		case "idle":
			return "idle agents (waiting)"
		}
		return val + " agents"
	case "age":
		switch val {
		case "fresh":
			return "fresh threads (under 10 min)"
		case "hour":
			return "threads from the last hour"
		case "day":
			return "threads from today"
		case "old":
			return "older threads"
		case "none":
			return "threads you never opened"
		}
		return val
	case "label", "tok", "domain":
		return val
	case "agent":
		return val + " agent"
	case "repo":
		return val + " repository"
	case "visit":
		switch val {
		case "heavy":
			return "frequently visited threads"
		case "frequent":
			return "regularly visited threads"
		case "low":
			return "rarely visited threads"
		case "zero":
			return "unvisited threads"
		}
	case "attention":
		switch val {
		case "waiting_on_human":
			return "stuck waiting for you"
		case "hot":
			return "touched in the last 5 min"
		}
	case "cadence":
		return val + " triage"
	case "favorite":
		return "starred favorite threads"
	case "priority":
		return "human priority " + val + " (P0 highest)"
	case "remind":
		if val == "due" {
			return "overdue reminders"
		}
		if val == "yes" {
			return "threads with a reminder set"
		}
		return val
	case "note":
		if val == "yes" {
			return "threads with a sticky note"
		}
		return val
	case "manual":
		if val == "yes" {
			return "manually blocked threads"
		}
		return val
	}
	return f
}

// jevRowScore pairs an inbox row with its Jev score and the human-readable
// reason it ranked where it did.
type jevRowScore struct {
	label  string
	score  float64
	reason string
}

func inboxTopScored(s *snapshot, st *store, n int) []jevRowScore {
	rows := rowsFor(s, st, view{Kind: "inbox"}, sortDefault)
	if len(rows) > n {
		rows = rows[:n]
	}
	var out []jevRowScore
	for _, r := range rows {
		score := st.jevPriority(r, time.Now().Unix())
		var parts []string
		for _, w := range sortedJevWeights(st) {
			if len(parts) >= 2 {
				break
			}
			if strings.HasPrefix(w.feature, "label:") && w.feature != "label:"+strings.Fields(r.Label)[0] {
				continue
			}
			if featureApplies(w.feature, r) {
				parts = append(parts, featureDescription(w.feature))
			}
		}
		reason := strings.Join(parts, ", ")
		if reason == "" {
			reason = "Jev score only"
		}
		out = append(out, jevRowScore{label: clip(r.Label, 22), score: score, reason: reason})
	}
	return out
}

func featureApplies(feature string, r row) bool {
	for _, f := range jevFeatures(r, time.Now().Unix()) {
		if f == feature {
			return true
		}
	}
	return false
}

// renderJevType is the free-text Jev feedback input. Type part of a feature
// name, see matching features, then + to prefer or - to demote.
func renderJevType(width, height int, names []string, active int, query string, weights []jevWeight) string {
	maxLines := height
	if height > 6 {
		maxLines = height - 1
	}
	sc := newScreen(width, maxLines, 10)
	sc.header(names, active)
	sc.emit(keyText + keyBold + "  Teach Jev" + keyReset)
	sc.emit(keyOverlay + "  Type a feature, then + to prefer or - to demote" + keyReset)
	sc.emit("")
	sc.emit(renderField(vimline.New(query).View("feature", true), sc.width))
	sc.emit("")
	headerN := len(sc.lines)
	footerN := 2 // rule + hintFooter
	visible := maxLines - headerN - footerN
	if visible < 2 {
		visible = 2
	}
	q := strings.ToLower(query)
	matched := 0
	for _, w := range weights {
		if q != "" && !strings.Contains(strings.ToLower(w.feature), q) && !strings.Contains(strings.ToLower(featureDescription(w.feature)), q) {
			continue
		}
		val := fmt.Sprintf("%+.2f", w.value)
		color := keyStGood
		if w.value < 0 {
			color = keyStBad
		}
		sc.emit("  " + color + pad(val, 7) + keyReset + keyText + featureDescription(w.feature) + keyReset)
		matched++
		if matched >= visible {
			break
		}
	}
	if matched == 0 && q != "" {
		sc.emit(keyOverlay + "  new feature: " + query + keyReset)
	}
	sc.rule()
	sc.emit(hintFooter("+", "prefer", "-", "demote", "esc", "cancel"))
	return sc.done()
}

// jevApplyFeedback turns dashboard text into weights or conditional rules.
// A bare word uses the known vocabulary. A sentence such as
// "billing over docs" is a comparison, not one label.
func jevApplyFeedback(st *store, text string, up bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	adj, rules := parseJevFeedback(text, nil)
	if len(adj) == 0 && len(rules) == 0 {
		feat := resolveJevToken(strings.ToLower(text), nil)
		if feat == "" {
			feat = "label:" + strings.ToLower(text)
		}
		sign := -0.5
		if up {
			sign = 0.5
		}
		adj = map[string]float64{feat: sign}
	} else if !jevTextHasPolarity(text) && !up {
		for f, d := range adj {
			adj[f] = -abs64(d)
		}
		for i := range rules {
			rules[i].Sign = -1
		}
	}
	st.applyJevDirective(adj, rules)
}

type jevWeight struct {
	feature string
	value   float64
}

func sortedJevWeights(st *store) []jevWeight {
	if st.Jev == nil || len(st.Jev.Weights) == 0 {
		return nil
	}
	out := make([]jevWeight, 0, len(st.Jev.Weights))
	for f, v := range st.Jev.Weights {
		if v != 0 {
			out = append(out, jevWeight{feature: f, value: v})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		ai, aj := abs64(out[i].value), abs64(out[j].value)
		if ai != aj {
			return ai > aj
		}
		return out[i].feature < out[j].feature
	})
	return out
}

func abs64(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

func filterByState(rows []row, state string) []row {
	if state == "" {
		return rows
	}
	out := make([]row, 0, len(rows))
	for _, r := range rows {
		if statusWord(r.Status) == state {
			out = append(out, r)
		}
	}
	return out
}

func rowMatches(r row, q string) bool {
	q = strings.ToLower(q)
	return strings.Contains(strings.ToLower(r.Label), q) ||
		strings.Contains(strings.ToLower(r.Note), q) ||
		strings.Contains(strings.ToLower(r.CWD), q) ||
		strings.Contains(strings.ToLower(r.PaneID), q) ||
		strings.Contains(strings.ToLower(r.Agent), q) ||
		strings.Contains(strings.ToLower(r.Workspace), q)
}

func filterRows(rows []row, query string) []row {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return rows
	}
	matches := map[string]bool{}
	for _, r := range rows {
		if rowMatches(r, q) {
			matches[r.PaneID] = true
			if r.IsSubpane && r.ParentPaneID != "" {
				matches[r.ParentPaneID] = true
			}
		}
	}
	out := make([]row, 0, len(rows))
	for _, r := range rows {
		if matches[r.PaneID] {
			out = append(out, r)
		}
	}
	return out
}

// pinSel returns the index of paneID in rows, or sel clamped into rows.
func pinSel(rows []row, sel int, paneID string) int {
	for i, r := range rows {
		if r.PaneID == paneID {
			return i
		}
	}
	if sel >= len(rows) {
		sel = len(rows) - 1
	}
	if sel < 0 {
		sel = 0
	}
	return sel
}

// anchorSel returns the index in next of the pane the cursor holds in cur.
// With no row at sel the fallback pane pins the selection.
func anchorSel(cur, next []row, sel int, fallback string) int {
	id := fallback
	if sel >= 0 && sel < len(cur) {
		id = cur[sel].PaneID
	}
	return pinSel(next, sel, id)
}

func formatLabelWithNote(label, note, remind string, labelW int, selected, due bool) string {
	if note == "" && remind == "" {
		return pad(clipTail(label, max(1, labelW-1)), labelW)
	}
	suffixPlain := ""
	if remind != "" {
		suffixPlain = " · " + remind
	}
	if note != "" {
		suffixPlain += " · " + note
	}
	maxName := max(4, labelW-stringWidth(suffixPlain)-1)
	if maxName < 4 {
		maxName = 4
	}
	clippedName := clipTail(label, maxName)
	rem := labelW - stringWidth(clippedName) - 3
	if rem < 4 {
		return pad(clipTail(label, max(1, labelW-1)), labelW)
	}
	if selected {
		return pad(clippedName+suffixPlain, labelW)
	}
	var b strings.Builder
	b.WriteString(clippedName)
	if remind != "" {
		color := keyAccentFg
		if due {
			color = keyStBad
		}
		shown := clip(remind, rem)
		b.WriteString(keySub + " · " + color + shown)
		rem -= stringWidth(shown) + 3
	}
	if note != "" && rem >= 4 {
		b.WriteString(keySub + " · " + clip(note, rem-3))
	}
	b.WriteString(keyText)
	return pad(b.String(), labelW)
}

func formatLabelWithTree(r row, remind string, labelW int, selected, due bool) string {
	treePrefix := "  "
	subBadge := ""
	activePillPlain := ""
	if r.IsSubpane {
		branch := r.TreeBranch
		if branch == "" {
			branch = "└─ "
		}
		treePrefix = "  " + branch
		if r.IsActiveInTab {
			activePillPlain = " [active]"
		}
	} else if r.SubpaneCount > 0 {
		if r.ActivePaneIdent != "" {
			activePillPlain = " [active: " + r.ActivePaneIdent + "]"
		}
		if r.Expanded {
			treePrefix = "▾ "
		} else {
			treePrefix = "▸ "
			plural := "subpanes"
			if r.SubpaneCount == 1 {
				plural = "subpane"
			}
			subBadge = fmt.Sprintf(" · %d %s", r.SubpaneCount, plural)
		}
	}

	pfxLen := stringWidth(treePrefix)
	badgeLen := stringWidth(subBadge)
	pillLen := stringWidth(activePillPlain)

	// In narrow layouts, gracefully degrade pills and badges so they never overflow labelW
	if pfxLen+pillLen+badgeLen > labelW-8 {
		if activePillPlain != "" && r.ActivePaneIdent != "" {
			activePillPlain = " [active]"
			pillLen = stringWidth(activePillPlain)
		}
	}
	if pfxLen+pillLen+badgeLen > labelW-8 {
		if subBadge != "" {
			subBadge = fmt.Sprintf(" (%d)", r.SubpaneCount)
			badgeLen = stringWidth(subBadge)
		}
	}
	if pfxLen+pillLen+badgeLen > labelW-4 {
		subBadge = ""
		badgeLen = 0
	}
	if pfxLen+pillLen+badgeLen > labelW-4 {
		activePillPlain = ""
		pillLen = 0
	}

	remW := labelW - pfxLen - badgeLen - pillLen
	if remW < 4 {
		remW = 4
	}

	remindW := 0
	if remind != "" {
		remindW = stringWidth(remind) + 3 // " · " + remind
	}

	// Name is primary: guarantee space so long notes never crush the tab name to 4 letters.
	maxName := remW - remindW
	if maxName < 16 {
		maxName = max(4, remW-remindW)
	}
	clippedName := clipTail(r.Label, maxName)
	rem := remW - stringWidth(clippedName) - remindW

	// Note preview: uses remaining space if ample (>=14); otherwise a compact indicator " · 📝"
	notePreview := ""
	if r.Note != "" {
		cleanNote := strings.ReplaceAll(r.Note, "\n", " ")
		if rem >= 14 {
			notePreview = " · " + clip(cleanNote, rem-3)
		} else if rem >= 5 {
			notePreview = " · 📝"
		}
	}

	remindPlain := ""
	if remind != "" {
		remindPlain = " · " + remind
	}

	if selected {
		core := clippedName + activePillPlain + subBadge + remindPlain + notePreview
		res := treePrefix + core
		if stringWidth(res) > labelW {
			res = clip(res, labelW)
		}
		return pad(res, labelW)
	}

	// Unselected styling
	var b strings.Builder
	if r.IsSubpane {
		b.WriteString(keyOverlay + treePrefix + keyReset)
	} else if r.SubpaneCount > 0 {
		if r.Expanded {
			b.WriteString(keyAccentFg + keyBold + "▾ " + keyReset)
		} else {
			b.WriteString(keyOverlay + "▸ " + keyReset)
		}
	} else {
		b.WriteString(treePrefix)
	}

	b.WriteString(keyText + clippedName + keyReset)

	if activePillPlain != "" {
		if r.IsSubpane || r.ActivePaneIdent == "" || activePillPlain == " [active]" {
			b.WriteString(keySurface + " [" + keyReset + keyStGood + "active" + keyReset + keySurface + "]" + keyReset)
		} else {
			b.WriteString(keySurface + " [" + keyReset + keyAccentFg + "active: " + keyReset + keyText + r.ActivePaneIdent + keyReset + keySurface + "]" + keyReset)
		}
	}

	if subBadge != "" {
		b.WriteString(keyOverlay + subBadge + keyReset)
	}

	if remind != "" {
		color := keyAccentFg
		if due {
			color = keyStBad
		}
		b.WriteString(keySub + " · " + color + remind + keyReset)
	}

	if notePreview != "" {
		b.WriteString(keySub + notePreview + keyReset)
	}

	res := b.String()
	if stringWidth(res) > labelW {
		res = clip(res, labelW)
	}
	return pad(res, labelW)
}

func remindBadge(r row, now int64) string {
	if r.RemindAt <= 0 {
		return ""
	}
	if r.RemindAt <= now {
		return "!"
	}
	return "~"
}

// remindWhen is the 12-hour phrase for a reminder. short fits a list cell.
// full is the sentence in the h dialog.
func remindWhen(at int64, now time.Time) (short, full string) {
	if at <= 0 {
		return "", "No reminder set"
	}
	t := time.Unix(at, 0).In(now.Location())
	clock := t.Format("3:04 PM")
	rel := t.Sub(now)
	y, m, d := now.Date()
	start := time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	sameDay := !t.Before(start) && t.Before(start.AddDate(0, 0, 1))
	tomorrow := !t.Before(start.AddDate(0, 0, 1)) && t.Before(start.AddDate(0, 0, 2))
	switch {
	case rel <= 0:
		late := -rel
		var lateText string
		switch {
		case late < time.Hour:
			lateText = fmt.Sprintf("overdue %dm", max(1, int(late.Minutes())))
		case late < 24*time.Hour:
			lateText = fmt.Sprintf("overdue %dh", max(1, int(late.Hours())))
		default:
			lateText = fmt.Sprintf("overdue %dd", max(1, int(late.Hours()/24)))
		}
		return lateText, "Overdue. It was due at " + clock
	case rel < time.Hour:
		mins := max(1, int(rel.Minutes()))
		s := fmt.Sprintf("in %dm", mins)
		return s, s + ", at " + clock
	case sameDay:
		return clock, "Today at " + clock
	case tomorrow:
		return "tmr " + clock, "Tomorrow at " + clock
	case rel < 7*24*time.Hour:
		day := t.Format("Mon")
		return day + " " + clock, day + " at " + clock
	default:
		date := t.Format("Jan 2")
		return date + " " + clock, date + " at " + clock
	}
}

func remindSummary(at int64, mode string, now time.Time) string {
	_, full := remindWhen(at, now)
	if at <= 0 {
		return full
	}
	if mode == "regardless" {
		return full + ". Stays hidden until then."
	}
	return full + ". Returns early if the agent replies."
}

// screen is the shared frame builder every dialog uses.
type screen struct {
	lines  []string
	width  int
	height int
}

func newScreen(width, height, minHeight int) *screen {
	if height < minHeight {
		height = minHeight
	}
	return &screen{width: width, height: height}
}

func (sc *screen) emit(line string) {
	for _, l := range strings.Split(line, "\n") {
		sc.lines = append(sc.lines, fitLine(l, sc.width))
	}
}

func (sc *screen) header(names []string, active int) {
	sc.emit(tabBar(names, active))
	sc.rule()
}

func (sc *screen) rule() {
	sc.emit(keySurface + strings.Repeat("─", max(8, sc.width-1)) + keyReset)
}

func (sc *screen) done() string {
	if len(sc.lines) > sc.height {
		sc.lines = sc.lines[:sc.height]
	}
	return paint(sc.lines)
}

// dialog: header, body closure, footer rule, hints.
func dialog(width, height, minHeight int, names []string, active int, body func(*screen), hints string) string {
	sc := newScreen(width, height, minHeight)
	sc.header(names, active)
	body(sc)
	sc.rule()
	var pairs []string
	for _, tok := range strings.Split(hints, ",") {
		tok = strings.TrimSpace(tok)
		if f := strings.Fields(tok); len(f) >= 2 {
			pairs = append(pairs, f[0], strings.Join(f[1:], " "))
		} else if len(f) == 1 {
			pairs = append(pairs, f[0], "")
		}
	}
	sc.emit(hintFooter(pairs...))
	return sc.done()
}

// renderFrame draws one screenful. Exposed via --render so screenshots and
// tests use the exact bytes a live session would show.
func tabBar(names []string, active int) string {
	var b strings.Builder
	for i, name := range names {
		if i == active {
			b.WriteString(keySelectBg + keySelectFg + keyBold + " " + name + " " + keyReset)
		} else {
			b.WriteString(keyOverlay + " " + name + " " + keyReset)
		}
		if i < len(names)-1 {
			b.WriteString(" ")
		}
	}
	return b.String()
}

func renderFrame(rows []row, sel, scrollOffset int, fv vimline.View, status string, width, height int, names []string, active int, metricKind, state string, sortOpts ...string) string {
	sortPill := ""
	if len(sortOpts) > 0 {
		sortPill = sortOpts[0]
	} else if active >= 0 && active < len(names) {
		switch names[active] {
		case "Inbox":
			sortPill = ""
		case "Favorites":
			sortPill = "Starred"
		case "Most used":
			sortPill = "Most used"
		default:
			sortPill = "Viewed recent"
		}
	}
	// The tab bar, hint, and search line are painted first and never scroll
	// away. Capping at height-1 keeps the last line from triggering terminal
	// auto-scroll on long tabs like All.
	if height < 6 {
		height = 6
	}
	maxLines := height
	if height > 6 {
		maxLines = height - 1
	}
	var lines []string
	emit := func(line string) { lines = append(lines, fitLine(line, width)) }
	emit(tabBar(names, active))
	leftSearch := renderField(fv, width)
	if !fv.Focused && state != "" {
		leftSearch = renderField(vimline.View{Label: "/", Focused: false}, width) +
			keyOverlay + "  " + statusColor(state) + "● " + state + keyReset
	}
	if sortPill != "" {
		pillPlain := " sort: " + sortPill + " "
		pillStyled := keySurface + "[" + keyReset + keyOverlay + "sort: " + keyAccentFg + keyBold + sortPill + keyReset + keySurface + "]" + keyReset
		leftLen := stringWidth(leftSearch)
		pillLen := stringWidth(pillPlain)
		if gap := width - leftLen - pillLen - 1; gap >= 2 {
			leftSearch += strings.Repeat(" ", gap) + pillStyled
		} else {
			leftSearch += "  " + pillStyled
		}
	}
	emit(leftSearch)
	emit(keySurface + strings.Repeat("─", max(8, width-1)) + keyReset)
	emit(listColHeader(width, metricKind))
	emit(keySurface + strings.Repeat("─", max(8, width-1)) + keyReset)
	hasShelf := status != "" || (sel >= 0 && sel < len(rows) && rows[sel].Note != "")
	visible := browseVisibleLines(height, hasShelf)
	if len(rows) > 0 && sel >= len(rows) {
		sel = len(rows) - 1
	}
	if sel < 0 {
		sel = 0
	}
	start := browseWindowOffset(sel, scrollOffset, len(rows), height, hasShelf)
	lastSection := ""
	// Column budget: a narrow overlay keeps the status dot and a short visit
	// count on the same row as a clipped label; a wide one gets the full form.
	narrow := width < 80
	starW, dotW, priW := 2, 2, 3
	actW := 24
	visW := 14
	if width >= 95 {
		visW = 20
	} else if narrow {
		actW = 14
		visW = 10
	}
	labelW := width - starW - dotW - priW - actW - visW
	if labelW < 4 {
		labelW = 4
	}
	now := time.Now().Unix()
	shown := 0
	for i, r := range rows {
		if i < start {
			continue
		}
		if shown >= visible {
			break
		}
		if r.Section != "" && r.Section != lastSection {
			if shown+1 >= visible {
				break
			}
			emit(sectionColor(r.Section) + keyBold + "  " + r.Section + keyReset)
			lastSection = r.Section
			shown++
		}
		starCell := "  "
		if r.Fav {
			starCell = keyStar + "*" + keyReset + " "
		}
		glyph, scol := statusMark(r.Status)
		// Prefix k puts the status dot immediately left of the name. The word
		// stays in its own column, and any sticky note sits dim beside the name.
		remind := ""
		if r.RemindAt > 0 {
			remind, _ = remindWhen(r.RemindAt, time.Unix(now, 0))
		}
		// Order matches beads-tui: status glyph, P0 pill, then the name.
		// Only the pill is priority-colored; the pane name stays body text.
		labelCell := formatLabelWithTree(r, remind, labelW, i == sel, r.RemindAt > 0 && r.RemindAt <= now)
		dotCell := scol + glyph + keyReset
		priCell := strings.Repeat(" ", priW)
		if badge := formatPriorityBadge(r); badge != "" {
			// One space after the pill so it sits next to the status dot.
			priCell = pad(badge+" ", priW)
		}
		actCell := agentActivityCell(r, width, i == sel, now)
		visCell := visitedCell(r, width, i == sel, now, metricKind)

		if i == sel {
			// Selected row: keep status color on the dot and priority color on
			// the P0 pill; the rest of the row uses the selection span.
			span := keySelectBg + keySelectFg + keyBold
			line := span
			if r.Fav {
				line += keyStar + "*" + span + " "
			} else {
				line += "  "
			}
			// Re-apply select bg after colored cells so the bar stays solid.
			line += scol + glyph + keySelectBg + keySelectFg + " "
			if badge := formatPriorityBadge(r); badge != "" {
				line += badge + keySelectBg + keySelectFg + keyBold + " "
			} else {
				line += strings.Repeat(" ", priW)
			}
			line += labelCell + actCell + visCell
			emit(pad(line, width) + keyReset)
		} else {
			// status-dot + P0 + name (priority-colored) + agent activity + visited
			emit(starCell + dotCell + " " + priCell + labelCell + actCell + visCell + keyReset)
		}
		shown++
	}
	if len(rows) == 0 {
		switch {
		case len(names) > 0 && names[active] == "Inbox":
			emit(keyOverlay + "  Inbox zero. All active threads are triaged." + keyReset)
		case len(names) > 0 && names[active] == "Favorites":
			emit(keyOverlay + "  Nothing pinned. Press m on a pane to mark it." + keyReset)
		case len(names) > 0 && names[active] == "Later":
			emit(keyOverlay + "  No reminders. Press h on a pane to set one." + keyReset)
		case len(names) > 0 && names[active] == "Transcripts":
			emit(keyOverlay + "  Press / and type. 1 typed, 2 any user, 3 replies, 4 everything." + keyReset)
		default:
			emit(keyOverlay + "  No panes in this tab." + keyReset)
		}
	}
	emit(keySurface + strings.Repeat("─", max(8, width-1)) + keyReset)
	if fv.Focused {
		if width < 80 {
			emit(hintFooter("enter", "jump", "j/k", "move", "esc", "normal", "ctrl+c", "close"))
		} else {
			emit(hintFooter("enter", "jump", "j/k", "move", "esc", "normal", "esc", "browse", "ctrl+c", "close"))
		}
	} else if width < 80 {
		spaceAction := ""
		if sel >= 0 && sel < len(rows) {
			if rows[sel].SubpaneCount > 0 {
				if rows[sel].Expanded {
					spaceAction = "collapse"
				} else {
					spaceAction = fmt.Sprintf("expand (%d)", rows[sel].SubpaneCount)
				}
			} else if rows[sel].IsSubpane {
				spaceAction = "collapse"
			}
		}
		if spaceAction != "" {
			emit(hintFooter("enter", "switch", "space", spaceAction, "e", "done", "h", "remind", "/", "search"))
		} else {
			emit(hintFooter("enter", "switch", "e", "done", "p", "pri", "h", "remind", "/", "search"))
		}
	} else {
		spaceAction := ""
		if sel >= 0 && sel < len(rows) {
			if rows[sel].SubpaneCount > 0 {
				if rows[sel].Expanded {
					spaceAction = "collapse"
				} else {
					spaceAction = fmt.Sprintf("expand (%d)", rows[sel].SubpaneCount)
				}
			} else if rows[sel].IsSubpane {
				spaceAction = "collapse"
			}
		}
		if spaceAction != "" {
			emit(hintFooter("enter", "switch", "space", spaceAction, "e", "done", "i", "teach", "p", "pri", "h", "remind", "n", "note", "!", "block", "/", "search"))
		} else {
			emit(hintFooter("enter", "switch", "e", "done", "i", "teach", "p", "pri", "J", "jev", "h", "remind", "n", "note", "!", "block", "/", "search"))
		}
	}
	extra := "arrows tabs  g i/l/t/r tab  space tree  m mark  z undo  b/w/i/d/a states  t c/r/x tab  ? help"
	if len(names) > 0 && names[active] == "Transcripts" {
		extra = "esc list  j/k  ctrl-u/d half  ctrl-n/p type-nav  / type  1-4 filter"
	}
	if len(names) > 0 && names[active] != "Inbox" && names[active] != "Later" && names[active] != "Transcripts" {
		extra += "   s sort"
	}
	if !fv.Focused && (strings.TrimSpace(fv.Text) != "" || state != "") {
		extra += "   esc clear"
	}
	emit(fitLine(keyOverlay+extra+keyReset, width-1))
	if status != "" {
		emit(keySub + status + keyReset)
	} else if sel >= 0 && sel < len(rows) && rows[sel].Note != "" {
		cleanNote := strings.ReplaceAll(rows[sel].Note, "\n", " ↵ ")
		emit(fitLine(keyAccentFg+"📝 note: "+keyReset+keyText+cleanNote+keyReset, width-1))
	}
	if len(lines) > maxLines {
		lines = lines[:maxLines]
	}
	var b strings.Builder
	b.WriteString("\x1b[2J\x1b[H")
	for i, line := range lines {
		if i > 0 {
			b.WriteString("\r\n")
		}
		b.WriteString(line)
	}
	return b.String()
}

func paint(lines []string) string {
	var b strings.Builder
	b.WriteString("\x1b[2J\x1b[H")
	for i, line := range lines {
		if i > 0 {
			b.WriteString("\r\n")
		}
		b.WriteString(line)
	}
	return b.String()
}

func formSummary(sort string, limit int, only, where string) string {
	n := "every"
	if limit > 0 {
		n = fmt.Sprintf("the %d", limit)
	}
	which := "panes"
	if only == "favorites" {
		which = "favorites"
	}
	place := ""
	if where == "here" {
		place = " in this workspace"
	}
	return fmt.Sprintf("Shows %s %s%s, %s.", n, which, place, strings.ToLower(sortLabel(canonicalSort(sort, ""))))
}

func choiceLines(labels []string, selected, width int) []string {
	var lines []string
	var b strings.Builder
	used := 2
	flush := func() {
		if b.Len() == 0 {
			return
		}
		lines = append(lines, b.String())
		b.Reset()
		used = 2
	}
	for i, label := range labels {
		chip := " " + label + " "
		gap := 0
		if used > 2 {
			gap = 2
		}
		if used+gap+len(chip) > width-1 && used > 2 {
			flush()
		}
		if used == 2 {
			b.WriteString("  ")
		} else {
			b.WriteString("  ")
			used += 2
		}
		if i == selected {
			b.WriteString(keySelectBg + keySelectFg + keyBold + chip + keyReset)
		} else {
			b.WriteString(keyOverlay + chip + keyReset)
		}
		used += len(chip)
	}
	flush()
	if len(lines) == 0 {
		return []string{""}
	}
	return lines
}

func fieldTitle(label string, focused bool) string {
	if focused {
		return keyAccentFg + keyBold + "  " + label + keyReset
	}
	return keyOverlay + "  " + label + keyReset
}

func sortLabels() []string {
	return []string{"Viewed recent", "Viewed oldest", "Most used", "Least used", "Agent recent", "Agent quiet"}
}
func limitLabels() []string { return []string{"10", "20", "50", "All"} }
func onlyLabels() []string  { return []string{"Any", "Favorites"} }
func whereLabels() []string { return []string{"Anywhere", "This workspace"} }

func sortOpts() []string  { return []string{"newest", "oldest", "most", "least"} }
func onlyOpts() []string  { return []string{"", "favorites"} }
func whereOpts() []string { return []string{"", "here"} }

func indexOf(opts []string, cur string) int {
	for i, o := range opts {
		if o == cur {
			return i
		}
	}
	return 0
}

func sortChoice(sort string) int {
	return indexOf(sortOpts(), sort)
}

func limitChoice(limit int) int {
	switch limit {
	case 10:
		return 0
	case 50:
		return 2
	case 0:
		return 3
	default:
		return 1
	}
}

func onlyChoice(only string) int   { return indexOf(onlyOpts(), only) }
func whereChoice(where string) int { return indexOf(whereOpts(), where) }

func cycle(n, i, dir int) int {
	return (i + dir + n) % n
}

func stepFormValue(field, dir int, sort string, limit int, only, where string) (string, int, string, string) {
	switch field {
	case 1:
		opts := sortOpts()
		sort = opts[cycle(len(opts), sortChoice(sort), dir)]
	case 2:
		opts := []int{10, 20, 50, 0}
		limit = opts[cycle(len(opts), limitChoice(limit), dir)]
	case 3:
		opts := onlyOpts()
		only = opts[cycle(len(opts), onlyChoice(only), dir)]
	case 4:
		opts := whereOpts()
		where = opts[cycle(len(opts), whereChoice(where), dir)]
	}
	return sort, limit, only, where
}

// renderForm is the criteria editor. Every choice is on screen. j/k moves
// between fields. h/l changes the highlighted choice. Letters type the name.
func renderForm(width, height int, names []string, active, field int, editing bool, fv vimline.View, sort string, limit int, only, where, status string) string {
	title := "New tab"
	if editing {
		title = "Edit tab"
	}
	sc := newScreen(width, height, 8)
	sc.header(names, active)
	sc.emit(keyText + keyBold + "  " + title + keyReset)
	sc.emit(keyOverlay + "  " + formSummary(sort, limit, only, where) + keyReset)
	sc.emit(fieldTitle("Name", field == 0))
	sc.emit(renderField(fv, sc.width))
	sc.emit(fieldTitle("Sort", field == 1))
	for _, line := range choiceLines(sortLabels(), sortChoice(sort), sc.width) {
		sc.emit(line)
	}
	sc.emit(fieldTitle("How many", field == 2))
	for _, line := range choiceLines(limitLabels(), limitChoice(limit), sc.width) {
		sc.emit(line)
	}
	sc.emit(fieldTitle("Pinned", field == 3))
	for _, line := range choiceLines(onlyLabels(), onlyChoice(only), sc.width) {
		sc.emit(line)
	}
	sc.emit(fieldTitle("Workspace", field == 4))
	for _, line := range choiceLines(whereLabels(), whereChoice(where), sc.width) {
		sc.emit(line)
	}
	sc.rule()
	sc.emit(hintFooter("j/k", "field", "h/l", "choice", "enter", "save", "esc", "cancel"))
	if status != "" {
		sc.emit(keySub + status + keyReset)
	}
	return sc.done()
}

// renderConfirm asks before a custom tab is removed. Cancel is selected.
func renderConfirm(width, height int, names []string, active, sel int, name string) string {
	return dialog(width, height, 8, names, active, func(sc *screen) {
		sc.emit("")
		sc.emit(keyText + keyBold + "  Delete " + name + "?" + keyReset)
		sc.emit(keyOverlay + "  The panes stay. Only this tab is removed." + keyReset)
		sc.emit("")
		for _, line := range choiceLines([]string{"Delete", "Cancel"}, sel, sc.width) {
			sc.emit(line)
		}
	}, "h/l choose,enter confirm,esc back")
}

func remindModeLabels() []string { return []string{"If no reply", "Regardless"} }
func remindModeOpts() []string   { return []string{"", "regardless"} }

func remindTimeField(has bool) int {
	if has {
		return 3
	}
	return 2
}

func remindPickField(has bool) int {
	if has {
		return 2
	}
	return 1
}

func remindModeField(has bool) int {
	if has {
		return 1
	}
	return 0
}

func remindActionLabels(has bool) []string {
	if has {
		return []string{"Update", "Cancel"}
	}
	return nil
}

// renderRemind is the reminder dialog. A set reminder is shown first, with
// Update and Cancel. A new reminder starts on Quick picks so enter sets 20min.
func renderRemind(width, height int, names []string, active, field, mode, action, pick int, picks []string, fv vimline.View, label string, has bool, existingAt int64, now time.Time) string {
	modeField, pickField, timeField := 0, 1, 2
	if has {
		modeField, pickField, timeField = 1, 2, 3
	}
	return dialog(width, height, 16, names, active, func(sc *screen) {
		sc.emit("")
		sc.emit(keyText + keyBold + "  Remind me about " + label + keyReset)
		sc.emit(keyOverlay + "  " + remindSummary(existingAt, remindModeOpts()[mode], now) + keyReset)
		sc.emit("")
		if has {
			sc.emit(fieldTitle("Reminder", field == 0))
			for _, line := range choiceLines(remindActionLabels(true), action, sc.width) {
				sc.emit(line)
			}
		}
		sc.emit(fieldTitle("Return to Inbox", field == modeField))
		for _, line := range choiceLines(remindModeLabels(), mode, sc.width) {
			sc.emit(line)
		}
		sc.emit(fieldTitle("Quick picks", field == pickField))
		for _, line := range choiceLines(picks, pick, sc.width) {
			sc.emit(line)
		}
		sc.emit(fieldTitle("Custom time", field == timeField))
		sc.emit(renderField(fv, sc.width))
		switch _, ok, desc := duration.Parse(fv.Text, now); {
		case ok:
			sc.emit(keyStGood + "  -> " + desc + keyReset)
		case strings.TrimSpace(fv.Text) == "":
			sc.emit(keyOverlay + "  -> type a time: 3h 2w 1d12h tomorrow, or clear" + keyReset)
		default:
			sc.emit(keyStBad + "  -> not a time. Units: min h d w mo y" + keyReset)
		}
	}, func() string {
		if field == timeField {
			return "enter save,ctrl+p pin pick,k picks,esc back"
		}
		if field == pickField {
			return "h/l pick,enter save,x remove pick,j time,esc back"
		}
		if has && field == 0 {
			return "h/l choice,enter do it,x cancel reminder,j next,esc back"
		}
		return "h/l choice,j picks,enter save,esc back"
	}())
}

func renderNote(width, height int, names []string, active int, fv vimline.View) string {
	return dialog(width, height, 8, names, active, func(sc *screen) {
		sc.emit("")
		sc.emit(keyText + keyBold + "  Sticky note" + keyReset)
		sc.emit(keyOverlay + "  Shows beside the tab name so you remember what this thread is waiting on." + keyReset)
		sc.emit("")
		sc.emit(renderField(fv, sc.width))
	}, "enter save,ctrl+u clear,esc cancel")
}

func teachPrefLabels() []string {
	// Great job is the ranking-review signal: the captain confirms the algo
	// ranked this thread well (e.g. a forgotten monitor that correctly rose).
	// It is a stronger positive RL label than Prefer and logs as intent=review.
	return []string{"Prefer (+)", "Great job (★)", "Neutral", "Demote (-)"}
}

type teachFeat struct {
	key string
	on  bool
}

func teachDefaultOn(f string, st *store) bool {
	kind, _, _ := strings.Cut(f, ":")
	switch kind {
	case "cadence", "visit", "age", "ws", "agent", "tok":
		// agent and tok are weak or noisy; captain must opt in.
		return false
	case "label", "repo":
		return st == nil || !st.jevCommon(f)
	default:
		return true
	}
}

func teachFeatureChoices(r row, st *store, now int64) []teachFeat {
	var on, off []teachFeat
	for _, f := range jevFeatures(r, now) {
		item := teachFeat{key: f, on: teachDefaultOn(f, st)}
		if item.on {
			on = append(on, item)
		} else {
			off = append(off, item)
		}
	}
	return append(on, off...)
}

func featureChipLabel(f string) string {
	kind, val, ok := strings.Cut(f, ":")
	if !ok {
		return f
	}
	switch kind {
	case "status", "agent", "domain", "repo", "label", "tok":
		return val
	case "age":
		return "viewed " + val
	case "agent_age":
		return "agent " + val
	case "visit":
		return "visits " + val
	case "attention":
		if val == "agent_fresh" {
			return "just finished"
		}
		if val == "radar" {
			return "unattended radar"
		}
		if val == "waiting_on_human" {
			return "waiting on you"
		}
		if val == "hot" {
			return "just touched"
		}
	case "cadence":
		return val
	case "note":
		return "note"
	case "manual":
		return "manual block"
	case "remind":
		if val == "due" {
			return "overdue"
		}
		return "reminder"
	case "favorite":
		return "favorite"
	case "priority":
		return val
	}
	return val
}

func teachChipLines(feats []teachFeat, sel int, focused bool, width int, weights map[string]float64) []string {
	if len(feats) == 0 {
		return []string{keyOverlay + "  no features on this thread" + keyReset}
	}
	labels := make([]string, len(feats))
	for i, f := range feats {
		mark := "[ ]"
		if f.on {
			mark = "[x]"
		}
		w := 0.0
		if weights != nil {
			w = weights[f.key]
		}
		labels[i] = fmt.Sprintf("%s %s %+.2f", mark, featureChipLabel(f.key), w)
	}
	highlight := sel
	if !focused {
		highlight = -1
	}
	return choiceLines(labels, highlight, width)
}

func enabledTeachFeatures(feats []teachFeat) []string {
	var out []string
	for _, f := range feats {
		if f.on {
			out = append(out, f.key)
		}
	}
	return out
}

// renderTeach draws the 'i' teach dialog: preference, human priority, feature chips,
// free text, and a pane audit-trail history feed.
// field: 0=preference 1=priority 2=features 3=instruction/review 4=history
func renderTeach(width, height int, names []string, active int, r row, field, pref, priChoice int, feats []teachFeat, featSel int, fv vimline.View, st *store, now int64, history []paneHistoryItem, histScroll int) string {
	weights := map[string]float64{}
	if st != nil && st.Jev != nil {
		weights = st.Jev.Weights
	}
	return dialog(width, height, 32, names, active, func(sc *screen) {
		sc.emit("")
		sc.emit(keyText + keyBold + "  Teach Jev: " + keyReset + keyAccentFg + keyBold + r.Label + keyReset + keyOverlay + " (" + r.PaneID + ")" + keyReset)

		statusStr := statusWord(r.Status)
		glyph, scol := statusMark(r.Status)
		meta := "  " + scol + glyph + " " + statusStr + keyReset
		if r.Note != "" {
			meta += keyOverlay + "  note: " + keyReset + keyText + r.Note + keyReset
		}
		if r.PrioritySet {
			meta += "  " + formatPriorityBadge(r)
		} else {
			meta += keyOverlay + "  -" + keyReset
		}
		score := st.jevPriority(r, now)
		scoreColor := keyStGood
		if score < 0 {
			scoreColor = keyStBad
		}
		meta += keyOverlay + "  score: " + keyReset + scoreColor + fmt.Sprintf("%+.2f", score) + keyReset
		sc.emit(meta)
		sc.emit(keyOverlay + "  Prefer/Demote move features. Great job reviews a good ranking. P0-P4 pin urgency." + keyReset)
		sc.emit("")
		sc.emit(fieldTitle("Preference", field == 0))
		for _, line := range choiceLines(teachPrefLabels(), pref, sc.width) {
			sc.emit(line)
		}
		sc.emit(fieldTitle("Priority (P0 highest)", field == 1))
		priLabels := priorityChoiceLabels()
		highlight := priChoice
		if field != 1 {
			highlight = -1
		}
		for _, line := range choiceLines(priLabels, highlight, sc.width) {
			sc.emit(line)
		}
		sc.emit(fieldTitle("Features to guide", field == 2))
		for _, line := range teachChipLines(feats, featSel, field == 2, sc.width, weights) {
			sc.emit(line)
		}
		instrTitle := "Instruction (optional)"
		if pref == 1 {
			instrTitle = "Review comment (why this ranking was right)"
		}
		sc.emit(fieldTitle(instrTitle, field == 3))
		sc.emit(renderField(fv, sc.width))
		histTitle := fmt.Sprintf("History (%d)", len(history))
		sc.emit(fieldTitle(histTitle, field == 4))
		for _, line := range historyFeedLines(history, histScroll, 6, sc.width, field == 4) {
			sc.emit(line)
		}
	}, "h/l choose,j/k field,space toggle,enter save,esc back")
}

// historyFeedLines renders a scrollable newest-first audit feed for one pane.
func historyFeedLines(items []paneHistoryItem, scroll, visible, width int, focused bool) []string {
	if len(items) == 0 {
		return []string{keyOverlay + "  no feedback or score traces for this pane yet" + keyReset}
	}
	if visible < 1 {
		visible = 1
	}
	if scroll < 0 {
		scroll = 0
	}
	if scroll > max(0, len(items)-visible) {
		scroll = max(0, len(items)-visible)
	}
	var out []string
	end := scroll + visible
	if end > len(items) {
		end = len(items)
	}
	for i := scroll; i < end; i++ {
		it := items[i]
		glyph, color := historyKindIcon(it.Kind)
		when := ago(it.At.Unix())
		head := fmt.Sprintf("%s %s  %s", glyph, it.Title, when)
		if it.Total > 0 {
			head += fmt.Sprintf("  rank %d/%d", it.Rank+1, it.Total)
		}
		if it.Kind == "score" || (it.Score != 0 && it.Kind != "priority") {
			head += fmt.Sprintf("  %+.2f", it.Score)
		}
		prefix := "  "
		if focused && i == scroll {
			prefix = keySelectBg + keySelectFg + keyBold + "> " + keyReset + color
			out = append(out, fitLine(prefix+head+keyReset, width))
		} else {
			out = append(out, fitLine(prefix+color+head+keyReset, width))
		}
		if body := strings.TrimSpace(it.Body); body != "" {
			out = append(out, fitLine(keyOverlay+"    "+clip(body, max(8, width-6))+keyReset, width))
		}
	}
	if scroll > 0 || end < len(items) {
		out = append(out, keyOverlay+fmt.Sprintf("  … %d more  (j/k scroll when History focused)", max(0, len(items)-visible))+keyReset)
	}
	return out
}

// renderPriority draws the standalone 'p' priority chooser.
func renderPriority(width, height int, names []string, active int, r row, choice int) string {
	return dialog(width, height, 10, names, active, func(sc *screen) {
		sc.emit("")
		sc.emit(keyText + keyBold + "  Priority: " + keyReset + keyAccentFg + keyBold + r.Label + keyReset + keyOverlay + " (" + r.PaneID + ")" + keyReset)
		sc.emit(keyOverlay + "  beads-style P0 (highest) through P4. Clear removes the pin." + keyReset)
		sc.emit("")
		for _, line := range choiceLines(priorityChoiceLabels(), choice, sc.width) {
			sc.emit(line)
		}
		if r.PrioritySet {
			sc.emit("")
			sc.emit(keyOverlay + "  current: " + keyReset + formatPriorityBadge(r))
		}
	}, "h/l choose,enter save,esc cancel")
}

func clipTail(s string, n int) string {
	rs := []rune(s)
	totalW := 0
	for _, r := range rs {
		totalW += runeWidth(r)
	}
	if totalW <= n {
		return s
	}
	if n <= 1 {
		return "…"
	}
	curW := 0
	startIdx := len(rs)
	for i := len(rs) - 1; i >= 0; i-- {
		rw := runeWidth(rs[i])
		if curW+rw > n-1 {
			break
		}
		curW += rw
		startIdx = i
	}
	return "…" + string(rs[startIdx:])
}

func clip(s string, n int) string {
	rs := []rune(s)
	totalW := 0
	for i, r := range rs {
		rw := runeWidth(r)
		if totalW+rw > n-1 {
			return string(rs[:i]) + "…"
		}
		totalW += rw
	}
	return s
}

func pad(s string, n int) string {
	w := stringWidth(s)
	if w >= n {
		return s
	}
	return s + strings.Repeat(" ", n-w)
}

func stripANSI(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b {
			for i < len(s) && s[i] != 'm' {
				i++
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// ---------------------------------------------------------------------------
// interactive picker
// ---------------------------------------------------------------------------

// logicalKey turns one keystroke into a name the picker understands.
// Herdr may deliver a raw byte or a CSI / kitty sequence. Both must work,

func runPicker() int {
	// Herdr writes keystrokes to this process's stdin pty. Read that fd.
	// A second /dev/tty open, plus stty size on every frame, dropped keys.
	tty := os.Stdin
	origCmd := exec.Command("stty", "-g")
	origCmd.Stdin = tty
	origStty, _ := origCmd.Output()
	raw := exec.Command("stty", "raw", "-echo")
	raw.Stdin = tty
	_ = raw.Run()
	defer func() {
		saved := strings.TrimSpace(string(origStty))
		if saved != "" {
			c := exec.Command("stty", saved)
			c.Stdin = tty
			_ = c.Run()
		} else {
			c := exec.Command("stty", "sane")
			c.Stdin = tty
			_ = c.Run()
		}
		tty.WriteString("\x1b[?25h")
		_ = closePopup()
	}()
	// The fields paint their own cursor cell, so the terminal cursor is hidden
	// for the whole session. It cannot drift and the frame is screenshot-exact.
	tty.WriteString("\x1b[?25l")

	st, err := loadStore()
	if err != nil {
		fmt.Fprintf(os.Stderr, "recall: %v\n", err)
		return 1
	}
	// Recall state is shared with hook and CLI processes. Under the flock and
	// the content fingerprint, a refused save rolls back under the lock and
	// the note never claims a save that did not happen.
	lk := &storeLock{}
	defer lk.release()
	searchEd := vimline.New(st.ActiveQuery)
	sel := 0
	status := ""
	searching := false
	stateFilter := st.ActiveState
	showHelp := false
	helpEd := vimline.New("")
	helpSearching := false
	helpSel := 0
	showJev := false
	jevSel := 0
	jevScrollOffset := 0
	helpScrollOffset := 0
	scrollOffset := 0
	jevTyping := false
	jevEd := vimline.New("")
	jevPointed := jevItem{}
	// The snapshot is frozen when the picker opens so j/k does not reshuffle
	// rows. Tab and sort changes reorder that frozen set on purpose.
	frozen, err := loadSnapshot()
	if err != nil {
		frozen = &snapshot{}
	}
	nowOpen := time.Now().Unix()
	if observeAgentActivity(frozen, st, nowOpen) {
		_ = saveStore(st)
	}
	st.observeRows(collectRows(frozen, st), nowOpen)
	tab := openTab(st)
	sortMode := st.ActiveSort
	if sortMode < 0 || sortMode >= sortCount {
		sortMode = sortDefault
	}
	creating := false
	editing := false
	editIdx := -1
	editName := ""
	formField := 0
	confirmName := ""
	confirmSel := 1
	tabKeys := keys.New()
	tabKeys.Register("t", map[string]string{
		"c": "tab-create",
		"r": "tab-revise",
		"x": "tab-delete",
	}, "c create   r revise   x delete")
	var commitRemind func()
	reminding := false
	remindField := 1
	remindMode := 0
	remindAction := 0
	remindHas := false
	remindExisting := int64(0)
	remindSel := 0
	remindPointed := ""
	doneStack := []string{}
	remindEd := vimline.New("")
	remindPaneID := ""
	remindLabel := ""
	noting := false
	noteEd := vimline.New("")
	notePaneID := ""
	noteLabel := ""
	teaching := false
	teachField := 0
	teachPref := 0
	teachPriChoice := 0 // 0=unset, 1..5 = P0..P4
	teachFeats := []teachFeat{}
	teachFeatSel := 0
	teachEd := vimline.New("")
	teachHistory := []paneHistoryItem{}
	teachHistScroll := 0
	prioritizing := false
	priChoice := 0
	priRow := row{}
	txHits := []txHit{}
	txRole := "typed"
	txSort := "relevance"
	txStamp := ""
	txLastQ := ""
	txGen := 0
	txBrowse := false
	txLines := []string{}
	txLine := 0
	txPrevID := ""
	txPrevLines := []string{}
	teachRow := row{}
	teachRank := 0
	teachTotal := 0
	formEd := vimline.New("")
	newSort, newOnly, newWhere := "newest", "", ""
	newLimit := 20
	var allRows []row
	var rows []row
	pointedID := ""
	rebuild := func() {
		vs := views(st)
		if tab >= len(vs) {
			tab = 0
		}
		if tab < 0 {
			tab = 0
		}
		allRows = rowsFor(frozen, st, vs[tab], sortMode, searchEd.String())
	}
	visible := func() []row {
		out := filterByState(allRows, stateFilter)
		if q := strings.TrimSpace(searchEd.String()); q != "" {
			out = filterRows(out, q)
		}
		return out
	}
	rebase := func(cur []row) []row {
		if cur != nil {
			cur = visible()
		}
		rebuild()
		next := visible()
		sel = anchorSel(cur, next, sel, st.ActivePaneID)
		return next
	}
	rebuild()
	// resync adopts another writer's on-disk update before this event is
	// handled, keeping the row the captain is pointing at selected by pane ID.
	resync := func(cur []row) []row {
		// Transcript hits use session ids, not live pane ids. Never replace
		// them with the pane list or j/k selection has nothing to move on.
		if views(st)[tab].Kind == "transcripts" {
			return transcriptRows(txHits)
		}
		if lk.acquire() != nil {
			return visible()
		}
		if fresh := refreshStore(st); fresh != st {
			st = fresh
			return rebase(cur)
		}
		return visible()
	}
	if st.ActivePaneID != "" {
		sel = pinSel(visible(), sel, st.ActivePaneID)
	}
	note := saveNote{}
	saveSt := func(tok uint64) bool {
		next, err := persistStore(lk, st)
		if next != st {
			st = next
			if views(st)[tab].Kind != "transcripts" {
				rows = rebase(rows)
			}
		}
		if err != nil {
			status = note.refuse(err, tok)
			return false
		}
		status = note.landed(status, tok)
		return true
	}
	// retry holds the token stamped on each refused mutation that an open
	// overlay can still retry in place, by the mutation's action and target.
	retry := map[string]uint64{}
	minted := viewTok
	// saveIn saves a mutation that an open overlay can retry in place, named
	// by its action and target. A refusal stamps it with a fresh token, and
	// only a later save of the same mutation carries that token, so each
	// retry resolves only its own refusal.
	saveIn := func(at string) bool {
		tok, ok := retry[at]
		if !ok {
			minted++
			tok = minted
		}
		if saveSt(tok) {
			delete(retry, at)
			return true
		}
		retry[at] = tok
		return false
	}
	// pointed reports whether the row the drawn cursor pointed at is still
	// the row under the cursor. A key never acts on a row the last frame did
	// not draw: not the neighbor the clamp picked when the pointed row left
	// the list, and not a row another writer added after the frame. With no
	// row drawn and none now there is nothing to act on, so the key falls
	// through to its empty-list behavior.
	pointed := func() bool {
		if pointedID != "" && sel >= 0 && sel < len(rows) && rows[sel].PaneID == pointedID {
			return true
		}
		if pointedID == "" && len(rows) == 0 {
			return true
		}
		status = note.post("list changed - review and retry")
		return false
	}
	persistView := func(list []row) {
		st.ActiveTab = tab
		st.ActiveTabSet = true
		st.ActiveSort = sortMode
		st.ActiveState = stateFilter
		st.ActiveQuery = searchEd.String()
		if sel >= 0 && sel < len(list) {
			st.ActivePaneID = list[sel].PaneID
		}
		// Transcript hit lists are session-id rows. Saving every frame races the
		// lock and rebase() would replace them with pane rows, resetting sel.
		if views(st)[tab].Kind == "transcripts" {
			return
		}
		saveSt(viewTok)
	}

	// commitTeach records full real-time teaching context and applies feedback.
	commitTeach := func() {
		text := strings.TrimSpace(teachEd.String())
		now := time.Now()
		nowUnix := now.Unix()

		selected := enabledTeachFeatures(teachFeats)
		named := jevIdentifiers(text)
		if len(named) > 0 {
			selected = withoutIDParts(selected, named)
			selected = append(selected, named...)
		}
		// Apply human P0-P4 pin from the teach dialog before scoring/logging.
		psTeach := st.ensurePane(teachRow.PaneID)
		applyPriorityChoice(psTeach, teachPriChoice)
		teachRow.PrioritySet = psTeach.PrioritySet
		teachRow.Priority = psTeach.Priority

		intent := "neutral"
		switch teachPref {
		case 0:
			intent = "prefer"
			st.jevPreferSelected(selected, true)
		case 1:
			// Great job: ranking-quality review. Stronger positive RL than prefer.
			intent = "review"
			st.jevReviewSelected(selected)
		case 3:
			intent = "demote"
			st.jevPreferSelected(selected, false)
		default:
			if text != "" {
				lower := strings.ToLower(text)
				if strings.Contains(lower, "block") || strings.Contains(lower, "wait") || strings.Contains(lower, "hold") || strings.Contains(lower, "until") || strings.Contains(lower, " over ") {
					intent = "directive"
				} else {
					intent = "feedback"
				}
			}
		}

		var ruleTexts []string
		if text != "" {
			adj, rules := parseJevFeedback(text, jevFeatures(teachRow, nowUnix))
			st.applyJevDirective(adj, rules)
			for _, rule := range rules {
				ruleTexts = append(ruleTexts, rule.Text)
			}
			if intent == "neutral" && (len(adj) > 0 || len(rules) > 0) {
				intent = "directive"
			}
		}

		cwd := ""
		for _, p := range frozen.Panes {
			if p.PaneID == teachRow.PaneID {
				cwd = p.CWD
				break
			}
		}

		queueCtx := make([]jevQueueContext, 0, len(allRows))
		for _, r := range allRows {
			queueCtx = append(queueCtx, jevQueueContext{
				PaneID:   r.PaneID,
				Label:    r.Label,
				Status:   statusWord(r.Status),
				Priority: st.jevPriority(r, nowUnix),
			})
		}

		tRecord := jevTeaching{
			ID:          fmt.Sprintf("teach-%d-%s", nowUnix, strings.ReplaceAll(teachRow.PaneID, ":", "-")),
			Timestamp:   nowUnix,
			TimeRFC3339: now.Format(time.RFC3339),
			Feedback:    text,
			Intent:      intent,
			Pane: jevPaneContext{
				PaneID:        teachRow.PaneID,
				Label:         teachRow.Label,
				Status:        statusWord(teachRow.Status),
				CWD:           cwd,
				Note:          teachRow.Note,
				ManualBlocked: teachRow.ManualBlocked,
				RemindAt:      teachRow.RemindAt,
				SnoozeMode:    teachRow.SnoozeMode,
				SnoozeState:   teachRow.SnoozeState,
				Done:          teachRow.Done,
				DoneAt:        teachRow.DoneAt,
				DoneState:     teachRow.DoneState,
				Visits:        teachRow.Visits,
				Last:          teachRow.Last,
				Priority:      teachRow.Priority,
				PrioritySet:   teachRow.PrioritySet,
				JevScore:      st.JevScore(teachRow.PaneID),
				JevPriority:   st.jevPriority(teachRow, nowUnix),
			},
			InboxRank:  teachRank,
			InboxTotal: teachTotal,
			Queue:      queueCtx,
			Features:   jevFeatures(teachRow, nowUnix),
			Selected:   selected,
			RuleTexts:  ruleTexts,
			Session: jevSessionContext{
				ActiveTab:    views(st)[tab].Kind,
				ActiveFilter: stateFilter,
				ActiveQuery:  searchEd.String(),
				SocketPath:   os.Getenv("HERDR_SOCKET_PATH"),
				FocusedPane:  frozen.FocusedPaneID,
			},
		}

		saved := commitTeaching(st, tRecord, func() bool {
			return saveIn(fmt.Sprintf("teach %q %d %q %q", teachRow.PaneID, teachPref, selected, text))
		})

		taughtID := teachRow.PaneID
		if saved {
			teaching = false
			switch {
			case teachPref == 0:
				status = "taught Jev: prefer " + teachRow.Label
			case teachPref == 1:
				status = "review: great ranking for " + teachRow.Label
			case teachPref == 3:
				status = "taught Jev: demote " + teachRow.Label
			case text != "":
				status = "taught Jev: " + clip(text, 28)
			default:
				status = "saved teaching for " + teachRow.Label
			}
		}
		rebuild()
		sel = pinSel(visible(), sel, taughtID)
	}

	commitPriority := func() {
		ps := st.ensurePane(priRow.PaneID)
		beforeSet, beforePri := ps.PrioritySet, ps.Priority
		applyPriorityChoice(ps, priChoice)
		if saveSt(0) {
			if ps.PrioritySet {
				status = "priority " + priorityLabel(true, ps.Priority) + ": " + priRow.Label
			} else {
				status = "priority cleared: " + priRow.Label
			}
			// Audit trail: priority pins are operator judgment, same log as teaches.
			if beforeSet != ps.PrioritySet || beforePri != ps.Priority {
				now := time.Now()
				feedback := "cleared priority"
				if ps.PrioritySet {
					feedback = "set " + priorityLabel(true, ps.Priority)
				}
				t := jevTeaching{
					ID:          fmt.Sprintf("priority-%d-%s", now.Unix(), strings.ReplaceAll(priRow.PaneID, ":", "-")),
					Timestamp:   now.Unix(),
					TimeRFC3339: now.Format(time.RFC3339),
					Feedback:    feedback,
					Intent:      "priority",
					Pane: jevPaneContext{
						PaneID: priRow.PaneID, Label: priRow.Label, Status: statusWord(priRow.Status),
						Priority: ps.Priority, PrioritySet: ps.PrioritySet,
						JevPriority: st.jevPriority(priRow, now.Unix()),
					},
					Features: jevFeatures(priRow, now.Unix()),
					Session:  jevSessionContext{ActiveTab: views(st)[tab].Kind, SocketPath: os.Getenv("HERDR_SOCKET_PATH"), FocusedPane: frozen.FocusedPaneID},
				}
				_ = commitTeaching(st, t, func() bool { return saveSt(0) })
			}
		}
		prioritizing = false
		rebuild()
		sel = pinSel(visible(), sel, priRow.PaneID)
	}

	// commitRemind parses the typed time and applies the snooze contract.
	commitRemind = func() {
		due, ok, desc := duration.Parse(remindEd.String(), time.Now())
		if !ok {
			status = "not a time. Units: min h d w mo y"
			return
		}
		ps := st.ensurePane(remindPaneID)
		if due > 0 {
			state := baselineState(liveStatusWord(frozen, remindPaneID))
			ps.RemindAt = due
			ps.SnoozeMode = remindModeOpts()[remindMode]
			ps.SnoozeState = state
			ps.Done = true
			ps.DoneAt = time.Now().Unix()
			ps.DoneState = state
			st.removeFromInbox(remindPaneID)
			status = "reminder set (" + desc + "): " + remindLabel
		} else if ps.RemindAt > 0 {
			// Clear cancels the snooze and returns the thread now.
			ps.RemindAt = 0
			ps.SnoozeMode = ""
			ps.SnoozeState = ""
			ps.Done = false
			st.addToInbox(remindPaneID)
			status = "reminder cleared: " + remindLabel
		} else {
			status = "no reminder set: " + remindLabel
		}
		saveSt(0)
		reminding = false
		rebuild()
	}

	clearRemind := func() {
		ps := st.ensurePane(remindPaneID)
		ps.RemindAt = 0
		ps.SnoozeMode = ""
		ps.SnoozeState = ""
		ps.Done = false
		st.addToInbox(remindPaneID)
		status = "reminder cleared: " + remindLabel
		saveSt(0)
		reminding = false
		remindHas = false
		remindExisting = 0
		rebuild()
	}

	// activeEd reports which vim editor owns the next key, if any.
	activeEd := func() *vimline.Editor {
		if teaching && teachField == 3 {
			return teachEd
		}
		if showHelp && helpSearching {
			return helpEd
		}
		if showJev && jevTyping {
			return jevEd
		}
		if noting {
			return noteEd
		}
		if searching {
			return searchEd
		}
		if creating && formField == 0 {
			return formEd
		}
		if reminding && remindField == remindTimeField(remindHas) {
			return remindEd
		}
		return nil
	}

	// Keys arrive through a channel so a held j can wait for its pair without
	// blocking the rest of the loop. keys.Split turns one read into ordered
	// logical keys, so a burst keeps every key instead of losing the tail.
	keyCh := make(chan string, 16)
	go func() {
		buf := make([]byte, 64)
		for {
			n, err := tty.Read(buf)
			if err != nil || n == 0 {
				close(keyCh)
				return
			}
			for _, k := range keys.Split(buf[:n]) {
				switch k {
				case "\x06":
					k = "ctrl-f"
				case "\x02":
					k = "ctrl-b"
				case "\x0b":
					k = "ctrl-k"
				}
				keyCh <- k
			}
		}
	}()

	// A local triager distilled from stored Jev scores and captain teaches
	// scores new arrivals. The paid proxy runs only when that model is absent.
	jevCh := make(chan map[string]jevScore, 1)
	cand := collectRows(frozen, st)
	if n := st.fitLocalTriager(cand, time.Now().Unix()); n > 0 {
		saveSt(0)
	}
	if jevEnabled() && !st.hasLocalTriager() {
		nowJ := time.Now().Unix()
		var fresh []row
		for _, r := range cand {
			if !inInbox(r, nowJ) {
				continue
			}
			if st.Jev != nil && st.Jev.ScoreKey[r.PaneID] == jevRowKey(r) {
				continue
			}
			fresh = append(fresh, r)
		}
		if len(fresh) > 0 {
			go func() {
				if sc := jevScoreRows(fresh, 2500*time.Millisecond); len(sc) > 0 {
					jevCh <- sc
				}
			}()
		}
	}
	applyJev := func(sc map[string]jevScore) {
		if len(sc) == 0 {
			return
		}
		st.ensureJev()
		if st.Jev.Scores == nil {
			st.Jev.Scores = map[string]float64{}
		}
		if st.Jev.ScoreKey == nil {
			st.Jev.ScoreKey = map[string]string{}
		}
		for id, v := range sc {
			st.Jev.Scores[id] = v.noul
			st.Jev.ScoreKey[id] = v.key
		}
		st.Jev.Proxy = jevProxyBin()
		saveSt(0)
		rows = rebase(rows)
	}

	txJobCh := make(chan txJob, 8)
	txResCh := make(chan txAsync, 8)
	txTimer := time.NewTimer(time.Hour)
	txTimer.Stop()
	var txPend txJob
	txPendOK := false
	go serveTranscriptJobs(txJobCh, txResCh)
	applyTx := func(res txAsync) {
		if res.Kind == "preview" {
			if sel >= 0 && sel < len(txHits) && txHits[sel].SessionID == res.PreviewID {
				if res.Err != nil {
					txPrevLines = []string{res.Err.Error()}
				} else if len(res.Lines) == 0 {
					txPrevLines = []string{"No nearby messages."}
				} else {
					txPrevLines = res.Lines
				}
			}
			return
		}
		if res.Gen != txGen {
			return
		}
		if res.Err != nil {
			status = clip(res.Err.Error(), 80)
			return
		}
		keepID := ""
		if sel >= 0 && sel < len(txHits) {
			keepID = txHits[sel].SessionID
		}
		txHits = finishTxHits(st, res.Hits, txRole, txSort, time.Now(), res.Indexed)
		txPrevID = ""
		if keepID != "" {
			for i := range txHits {
				if txHits[i].SessionID == keepID {
					sel = i
					break
				}
			}
		}
		if sel >= len(txHits) {
			sel = max(0, len(txHits)-1)
		}
		if sel < 0 {
			sel = 0
		}
		status = fmt.Sprintf("%s \u00b7 %d matches \u00b7 row %d of %d", txRoleLabel(txRole), len(txHits), min(sel+1, len(txHits)), len(txHits))
	}
	refreshTx := func(q string) {
		q = strings.TrimSpace(q)
		stamp := txRole + "\x00" + txSort + "\x00" + q
		if stamp == txStamp {
			return
		}
		txStamp = stamp
		if len([]rune(q)) < 2 {
			txHits = nil
			txLastQ = ""
			status = txRoleLabel(txRole)
			return
		}
		if txLastQ != "" && strings.HasPrefix(strings.ToLower(q), txLastQ) {
			txHits = filterHits(txHits, q)
			txPrevID = ""
			if sel >= len(txHits) {
				sel = 0
			}
		}
		txLastQ = strings.ToLower(q)
		txGen++
		txPend = txJob{Gen: txGen, Query: q, Role: txRole, Sort: txSort}
		txPendOK = true
		if !txTimer.Stop() {
			select {
			case <-txTimer.C:
			default:
			}
		}
		txTimer.Reset(120 * time.Millisecond)
		status = txRoleLabel(txRole) + " \u00b7 searching"
	}
	rankSelectedTx := func(up bool) {
		if sel < 0 || sel >= len(txHits) {
			return
		}
		h := txHits[sel]
		st.rankTranscript(h, up)
		word := "down"
		if up {
			word = "up"
		}
		now := time.Now()
		recordJevTeaching(st, jevTeaching{
			Timestamp:   now.Unix(),
			TimeRFC3339: now.Format(time.RFC3339),
			Feedback:    "ranked " + word,
			Intent:      map[bool]string{true: "prefer", false: "demote"}[up],
			Pane:        jevPaneContext{PaneID: h.SessionID, Label: txTitle(h, txLive{}), CWD: h.CWD, Note: h.Snippet},
			Features:    jevFeatures(hitAsRow(h), now.Unix()),
			Session:     jevSessionContext{ActiveTab: "Transcripts", ActiveFilter: txRole, ActiveQuery: searchEd.String()},
		})
		if saveSt(0) {
			_ = logJevTeaching(st.Jev.Teachings[len(st.Jev.Teachings)-1])
		}
		txHits = finishTxHits(st, txHits, txRole, txSort, now, true)
		if sel >= len(txHits) {
			sel = max(0, len(txHits)-1)
		}
		status = "ranked " + word + ": " + txTitle(h, txLiveMeta(frozen, h.SessionID))
	}

	for {
		rows = resync(rows)
		if views(st)[tab].Kind == "transcripts" {
			rows = transcriptRows(txHits)
		}
		if sel >= len(rows) {
			sel = len(rows) - 1
		}
		if sel < 0 {
			sel = 0
		}
		// Keep the transcript status line in sync with selection motion.
		if views(st)[tab].Kind == "transcripts" && len(txHits) > 0 {
			status = fmt.Sprintf("%s \u00b7 %d matches \u00b7 row %d of %d", txRoleLabel(txRole), len(txHits), sel+1, len(txHits))
		}
		if !showJev && !reminding && !teaching && !prioritizing {
			note.stale()
			clear(retry)
		}
		persistView(rows)
		status = note.keep(status)
		w, h := termSize(tty)
		hasShelf := status != "" || (sel >= 0 && sel < len(rows) && rows[sel].Note != "")
		vis := browseVisibleLines(h, hasShelf)
		scrollOffset = browseWindowOffset(sel, scrollOffset, len(rows), h, hasShelf)
		pointedID = ""
		if sel < len(rows) {
			pointedID = rows[sel].PaneID
		}
		if views(st)[tab].Kind == "transcripts" && sel >= 0 && sel < len(txHits) && txHits[sel].SessionID != txPrevID {
			hit := txHits[sel]
			txPrevID = hit.SessionID
			txPrevLines = []string{"loading thread"}
			go func(id string, msg int64, gen int) {
				lines, err := previewTranscript(id, msg)
				txResCh <- txAsync{Kind: "preview", Gen: gen, PreviewID: id, Lines: lines, Err: err}
			}(hit.SessionID, hit.MsgID, txGen)
		}
		var frame string
		switch {
		case txBrowse:
			frame = renderTranscript(w, h, txLines, txLine)
		case showHelp:
			entries := filterHelpEntries(allHelpEntries(), helpEd.Text())
			helpScrollOffset = helpWindowOffset(helpSel, helpScrollOffset, len(entries), h)
			frame = renderHelp(w, h, helpEd.View("/", helpSearching), helpSel, helpScrollOffset)
		case showJev:
			ex := 0
			if st.Jev != nil {
				ex = st.Jev.Examples
			}
			if jevTyping {
				frame = renderJevType(w, h, viewNames(st), tab, jevEd.Text(), sortedJevWeights(st))
			} else {
				items := jevSelectableItems(st)
				if jevSel >= len(items) {
					jevSel = max(0, len(items)-1)
				}
				jevPointed = jevItem{}
				if jevSel < len(items) {
					jevPointed = items[jevSel]
				}
				inboxTop := inboxTopScored(frozen, st, 5)
				jevScrollOffset = jevWindowOffset(jevSel, jevScrollOffset, len(items), h, len(inboxTop))
				frame = renderJev(w, h, viewNames(st), tab, items, jevSel, jevScrollOffset, ex, inboxTop)
			}
		case confirmName != "":
			frame = renderConfirm(w, h, viewNames(st), tab, confirmSel, confirmName)
		case reminding:
			picks := st.getSnoozePicks()
			remindPointed = ""
			if remindSel < len(picks) {
				remindPointed = picks[remindSel]
			}
			frame = renderRemind(w, h, viewNames(st), tab, remindField, remindMode, remindAction, remindSel, picks, remindEd.View("at", remindField == remindTimeField(remindHas)), remindLabel, remindHas, remindExisting, time.Now())
		case noting:
			frame = renderNote(w, h, viewNames(st), tab, noteEd.View("note", true))
		case prioritizing:
			frame = renderPriority(w, h, viewNames(st), tab, priRow, priChoice)
		case teaching:
			reasonLabel := "reason"
			if teachPref == 1 {
				reasonLabel = "review"
			}
			frame = renderTeach(w, h, viewNames(st), tab, teachRow, teachField, teachPref, teachPriChoice, teachFeats, teachFeatSel, teachEd.View(reasonLabel, teachField == 3), st, time.Now().Unix(), teachHistory, teachHistScroll)
		case creating:
			frame = renderForm(w, h, viewNames(st), tab, formField, editing, formEd.View("Name", formField == 0), newSort, newLimit, newOnly, newWhere, status)
		default:
			v := views(st)[tab]
			if v.Kind == "transcripts" {
				live := false
				var hit txHit
				if sel >= 0 && sel < len(txHits) {
					hit = txHits[sel]
					live = livePaneForSession(frozen, hit.SessionID) != ""
				}
				frame = renderTranscriptSplit(w, h, viewNames(st), tab, searchEd.View("/", searching), status, txRole, txSort, searchEd.String(), txHits, frozen, st, sel, scrollOffset, hit, live, txPrevLines)
				break
			}
			kind := "both"
			if v.Kind == "custom" {
				kind = canonicalSort(st.Tabs[v.Idx].Sort, st.Tabs[v.Idx].Dir)
				if sortMode != sortDefault {
					kind = sortHow(sortMode, kind)
				}
			} else if sortMode != sortDefault {
				kind = sortHow(sortMode, "both")
			}
			frame = renderFrame(rows, sel, scrollOffset, searchEd.View("/", searching), status, w, h, viewNames(st), tab, kind, stateFilter, activeSortLabel(st, v, sortMode))
		}
		// The lock is dropped before the frame write and the wait for input,
		// so hooks never stall behind a slow terminal or an idle picker, and
		// re-taken before the next mutation.
		lk.release()
		tty.WriteString(frame)
		note.rendered(frame)

		var key string
		if ed := activeEd(); ed != nil && ed.PendingJ() {
			// One j is held. Give its pair a short window, then let it through.
			select {
			case k, ok := <-keyCh:
				if !ok {
					return 0
				}
				key = k
			case <-time.After(150 * time.Millisecond):
				ed.FlushJ()
				continue
			case res := <-txResCh:
				applyTx(res)
				continue
			case <-txTimer.C:
				if txPendOK {
					txPendOK = false
					select {
					case txJobCh <- txPend:
					default:
					}
				}
				continue
			}
		} else {
			select {
			case k, ok := <-keyCh:
				if !ok {
					return 0
				}
				key = k
			case sc := <-jevCh:
				rows = resync(rows)
				applyJev(sc)
				continue
			case res := <-txResCh:
				applyTx(res)
				continue
			case <-txTimer.C:
				if txPendOK {
					txPendOK = false
					select {
					case txJobCh <- txPend:
					default:
					}
				}
				continue
			}
		}
		rows = resync(rows)
		if key == "" {
			continue
		}
		if os.Getenv("RECALL_DEBUG") != "" {
			f, _ := os.OpenFile("/tmp/recall-keys.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if f != nil {
				fmt.Fprintf(f, "key=%q tab=%d searching=%v rows=%d sel=%d\n", key, tab, searching, len(rows), sel)
				f.Close()
			}
		}
		if key == "\x03" || key == "ctrl-c" {
			return 0
		}
		half := max(1, (h-3)/2)
		if txBrowse {
			switch key {
			case "j", "down":
				if txLine < len(txLines)-1 {
					txLine++
				}
			case "k", "up":
				if txLine > 0 {
					txLine--
				}
			case "g":
				txLine = 0
			case "G":
				txLine = max(0, len(txLines)-1)
			case "f":
				if sel >= 0 && sel < len(txHits) {
					pane, err := forkPiSession(txHits[sel])
					if err != nil {
						status = err.Error()
					} else {
						status = "forked in " + pane
					}
				}
			case "esc", "q":
				txBrowse = false
				status = ""
			}
			continue
		}
		if showHelp {
			helpVis := helpVisibleLines(h)
			entries := filterHelpEntries(allHelpEntries(), helpEd.Text())
			total := len(entries)
			helpScrollOffset = helpWindowOffset(helpSel, helpScrollOffset, total, h)
			if helpSel >= total {
				helpSel = max(0, total-1)
			}
			if helpSel < 0 {
				helpSel = 0
			}
			if helpSearching {
				// List navigation while typing in Help search (never delete query text).
				if key == "ctrl-f" || key == "pagedown" {
					helpSel = minInt(helpSel+helpVis, max(0, total-1))
					continue
				}
				if key == "ctrl-b" || key == "pageup" {
					helpSel = max(0, helpSel-helpVis)
					continue
				}
				if key == "ctrl-d" {
					helpSel = minInt(helpSel+half, max(0, total-1))
					continue
				}
				if key == "ctrl-n" || key == "down" {
					if helpSel < total-1 {
						helpSel++
					}
					continue
				}
				if key == "ctrl-p" || key == "up" || key == "ctrl-k" {
					if helpSel > 0 {
						helpSel--
					}
					continue
				}
				switch helpEd.Feed(key) {
				case vimline.ActOut:
					helpSearching = false
				case vimline.ActCancel:
					showHelp = false
					helpSearching = false
				case vimline.ActDown:
					if helpSel < total-1 {
						helpSel++
					}
				case vimline.ActUp:
					if helpSel > 0 {
						helpSel--
					}
				case vimline.ActFirst:
					helpSel = 0
				case vimline.ActLast:
					helpSel = max(0, total-1)
				case vimline.ActPageDown:
					helpSel = minInt(helpSel+half, max(0, total-1))
				case vimline.ActPageUp:
					helpSel = max(0, helpSel-half)
				}
			} else {
				switch key {
				case "/":
					helpSearching = true
					helpEd = vimline.New("")
					helpSel = 0
				case "j", "down":
					if helpSel < total-1 {
						helpSel++
					}
				case "k", "up":
					if helpSel > 0 {
						helpSel--
					}
				case "g":
					helpSel = 0
				case "G":
					helpSel = max(0, total-1)
				case "ctrl-d":
					helpSel = minInt(helpSel+half, max(0, total-1))
				case "ctrl-u":
					helpSel = max(0, helpSel-half)
				case "ctrl-f", "pagedown":
					helpSel = minInt(helpSel+helpVis, max(0, total-1))
				case "ctrl-b", "pageup":
					helpSel = max(0, helpSel-helpVis)
				case "H":
					helpSel = minInt(total-1, helpScrollOffset)
				case "M":
					helpSel = minInt(total-1, helpScrollOffset+helpVis/2)
				case "L":
					helpSel = minInt(total-1, max(0, helpScrollOffset+helpVis-1))
				case "?", "q", "esc":
					showHelp = false
				}
			}
			continue
		}
		if showJev {
			items := jevSelectableItems(st)
			total := len(items)
			inboxTop := inboxTopScored(frozen, st, 5)
			jevVis := jevVisibleLines(h, len(inboxTop))
			jevScrollOffset = jevWindowOffset(jevSel, jevScrollOffset, total, h, len(inboxTop))
			if jevSel >= total {
				jevSel = max(0, total-1)
			}
			if jevSel < 0 {
				jevSel = 0
			}
			if jevTyping {
				switch key {
				case "+", "=", "-":
					status = "teach with i on a row"
					jevTyping = false
				case "esc":
					jevTyping = false
				default:
					jevEd.Feed(key)
				}
				continue
			}
			switch key {
			case "i":
				status = "teach with i on a row"
			case "esc", "q":
				showJev = false
			case "j", "down":
				if jevSel < total-1 {
					jevSel++
				}
			case "k", "up":
				if jevSel > 0 {
					jevSel--
				}
			case "g":
				jevSel = 0
			case "G":
				jevSel = max(0, total-1)
			case "H":
				jevSel = minInt(total-1, jevScrollOffset)
			case "M":
				jevSel = minInt(total-1, jevScrollOffset+jevVis/2)
			case "L":
				jevSel = minInt(total-1, max(0, jevScrollOffset+jevVis-1))
			case "ctrl-d":
				jevSel = minInt(jevSel+half, max(0, total-1))
			case "ctrl-u":
				jevSel = max(0, jevSel-half)
			case "ctrl-f", "pagedown":
				jevSel = minInt(jevSel+jevVis, max(0, total-1))
			case "ctrl-b", "pageup":
				jevSel = max(0, jevSel-jevVis)
			case "enter":
				var it jevItem
				if jevSel < len(items) {
					it = items[jevSel]
				}
				if it.feature != jevPointed.feature || it.ruleID != jevPointed.ruleID {
					status = note.post("list changed - review and retry")
				} else if jevSel < len(items) {
					st.ensureJev()
					if it.ruleID != "" {
						st.removeJevRule(it.ruleID)
					} else {
						delete(st.Jev.Weights, it.feature)
					}
					saveIn(fmt.Sprintf("jev %q %q", it.feature, it.ruleID))
					items = jevSelectableItems(st)
					if jevSel >= len(items) {
						jevSel = max(0, len(items)-1)
					}
					rebuild()
				}
			}
			continue
		}
		if reminding && !showHelp {
			picks := st.getSnoozePicks()
			timeField := remindTimeField(remindHas)
			pickField := remindPickField(remindHas)
			modeField := remindModeField(remindHas)
			if remindField == timeField {
				switch key {
				case "ctrl+p":
					txt := strings.TrimSpace(remindEd.String())
					if _, ok, _ := duration.Parse(txt, time.Now()); ok {
						if st.pinSnoozePick(txt) {
							if saveIn(fmt.Sprintf("pin %q", txt)) {
								status = "pinned quick pick: " + txt
							}
							remindField = pickField
							picks = st.getSnoozePicks()
							remindSel = indexOf(picks, txt)
						} else {
							status = "quick pick already exists: " + txt
						}
					} else {
						status = "cannot pin: not a valid time"
					}
					continue
				case "esc":
					if remindEd.Mode() == vimline.ModeInsert {
						remindEd.Feed(key)
					} else {
						remindField = pickField
					}
					continue
				case "k", "up":
					if remindEd.Mode() != vimline.ModeInsert {
						remindField = pickField
						continue
					}
				}
				switch remindEd.Feed(key) {
				case vimline.ActAccept:
					commitRemind()
				case vimline.ActUp:
					remindField = pickField
				case vimline.ActCancel:
					remindField = pickField
				}
				continue
			}

			switch key {
			case "j", "down", "tab":
				if remindField < timeField {
					remindField++
				}
			case "k", "up":
				if remindField > 0 {
					remindField--
				}
			case "h", "left":
				switch remindField {
				case 0:
					if remindHas {
						remindAction = cycle(2, remindAction, -1)
					} else {
						remindMode = cycle(len(remindModeOpts()), remindMode, -1)
					}
				default:
					if remindField == modeField {
						remindMode = cycle(len(remindModeOpts()), remindMode, -1)
					} else if remindField == pickField {
						remindSel = cycle(len(picks), remindSel, -1)
						remindEd = vimline.New(picks[remindSel])
					}
				}
			case "l", "right":
				switch remindField {
				case 0:
					if remindHas {
						remindAction = cycle(2, remindAction, 1)
					} else {
						remindMode = cycle(len(remindModeOpts()), remindMode, 1)
					}
				default:
					if remindField == modeField {
						remindMode = cycle(len(remindModeOpts()), remindMode, 1)
					} else if remindField == pickField {
						remindSel = cycle(len(picks), remindSel, 1)
						remindEd = vimline.New(picks[remindSel])
					}
				}
			case "x":
				if remindHas && remindField == 0 {
					clearRemind()
				} else if remindField == pickField && (remindSel >= len(picks) || picks[remindSel] != remindPointed) {
					status = note.post("list changed - review and retry")
				} else if remindField == pickField && len(picks) > 1 {
					removed := picks[remindSel]
					st.removeSnoozePick(remindSel)
					if saveIn(fmt.Sprintf("unpick %q", removed)) {
						status = "removed quick pick: " + removed
					}
					picks = st.getSnoozePicks()
					if remindSel >= len(picks) {
						remindSel = len(picks) - 1
					}
					remindEd = vimline.New(picks[remindSel])
				}
			case "enter":
				if remindHas && remindField == 0 {
					if remindAction == 1 {
						clearRemind()
					} else {
						remindField = pickField
					}
				} else {
					commitRemind()
				}
			case "esc", "q":
				reminding = false
				status = ""
			}
			continue
		}
		if prioritizing && !showHelp {
			switch key {
			case "h", "left":
				priChoice = cycle(6, priChoice, -1)
			case "l", "right":
				priChoice = cycle(6, priChoice, 1)
			case "0", "1", "2", "3", "4":
				priChoice = int(key[0]-'0') + 1
			case "-", "x", "c":
				priChoice = 0
			case "enter":
				commitPriority()
			case "esc", "q":
				prioritizing = false
				status = ""
			}
			continue
		}
		if teaching && !showHelp {
			switch key {
			case "esc":
				if teachField == 3 && teachEd.Mode() == vimline.ModeInsert {
					teachEd.Feed(key)
					continue
				}
				if teachField > 0 {
					teachField--
					continue
				}
				teaching = false
				status = ""
				continue
			case "enter":
				if teachField == 3 {
					if teachEd.Feed(key) == vimline.ActAccept {
						commitTeach()
					}
					continue
				}
				if teachField == 4 {
					// History is read-only audit. Enter still saves the teach form.
					commitTeach()
					continue
				}
				commitTeach()
				continue
			case "j", "down", "tab":
				if teachField == 3 && teachEd.Mode() == vimline.ModeInsert {
					teachEd.Feed(key)
					continue
				}
				if teachField == 4 && key != "tab" {
					if teachHistScroll < max(0, len(teachHistory)-1) {
						teachHistScroll++
					}
					continue
				}
				if teachField < 4 {
					teachField++
				}
				continue
			case "k", "up":
				if teachField == 3 && teachEd.Mode() == vimline.ModeInsert {
					teachEd.Feed(key)
					continue
				}
				if teachField == 4 {
					if teachHistScroll > 0 {
						teachHistScroll--
					} else {
						teachField--
					}
					continue
				}
				if teachField > 0 {
					teachField--
				}
				continue
			case "ctrl-d":
				if teachField == 4 {
					teachHistScroll = min(teachHistScroll+3, max(0, len(teachHistory)-1))
					continue
				}
			case "ctrl-u":
				if teachField == 4 {
					teachHistScroll = max(0, teachHistScroll-3)
					continue
				}
			}
			if teachField == 0 {
				switch key {
				case "h", "left":
					teachPref = cycle(4, teachPref, -1)
				case "l", "right":
					teachPref = cycle(4, teachPref, 1)
				}
				continue
			}
			if teachField == 1 {
				switch key {
				case "h", "left":
					teachPriChoice = cycle(6, teachPriChoice, -1)
				case "l", "right":
					teachPriChoice = cycle(6, teachPriChoice, 1)
				case "0", "1", "2", "3", "4":
					teachPriChoice = int(key[0]-'0') + 1
				case "-", "x", "c":
					teachPriChoice = 0
				}
				continue
			}
			if teachField == 2 {
				n := len(teachFeats)
				switch key {
				case "h", "left":
					if n > 0 {
						teachFeatSel = cycle(n, teachFeatSel, -1)
					}
				case "l", "right":
					if n > 0 {
						teachFeatSel = cycle(n, teachFeatSel, 1)
					}
				case " ", "x":
					if n > 0 && teachFeatSel >= 0 && teachFeatSel < n {
						teachFeats[teachFeatSel].on = !teachFeats[teachFeatSel].on
					}
				case "a":
					allOn := true
					for _, f := range teachFeats {
						if !f.on {
							allOn = false
							break
						}
					}
					for i := range teachFeats {
						teachFeats[i].on = !allOn
					}
				}
				continue
			}
			switch teachEd.Feed(key) {
			case vimline.ActAccept:
				commitTeach()
			case vimline.ActCancel, vimline.ActUp:
				teachField = 2
			}
			continue
		}
		if noting && !showHelp {
			switch noteEd.Feed(key) {
			case vimline.ActAccept:
				status = commitNote(st, notePaneID, noteLabel, noteEd.String())
				saveSt(0)
				noting = false
				rebuild()
			case vimline.ActOut, vimline.ActCancel:
				noting = false
				status = ""
			}
			continue
		}
		if searching && !showHelp {
			if views(st)[tab].Kind == "transcripts" && key == "esc" {
				// One Esc leaves the field and keeps the filter so j/k move hits.
				searching = txSearchEsc(searchEd, searching)
				refreshTx(searchEd.String())
				continue
			}
			// Half-page and full-page navigation while search is focused across all tabs (never delete query text).
			if key == "ctrl-u" || key == "ctrl-d" || key == "ctrl-f" || key == "ctrl-b" || key == "pageup" || key == "pagedown" {
				step := half
				if key == "ctrl-f" || key == "ctrl-b" || key == "pageup" || key == "pagedown" {
					step = vis
				}
				if views(st)[tab].Kind == "transcripts" {
					step = txHalfPage(h)
					if key == "ctrl-f" || key == "ctrl-b" || key == "pageup" || key == "pagedown" {
						step = txHalfPage(h) * 2
					}
				}
				if key == "ctrl-d" || key == "ctrl-f" || key == "pagedown" {
					sel = moveSel(sel, step, len(rows))
				} else {
					sel = moveSel(sel, -step, len(rows))
				}
				continue
			}
			if views(st)[tab].Kind == "transcripts" {
				if role, ok := txRoleFromKey(key); ok && searchEd.Mode() != vimline.ModeInsert {
					txRole = role
					txStamp = ""
					refreshTx(searchEd.String())
					continue
				}
			}
			if views(st)[tab].Kind == "transcripts" && (key == "+" || key == "=" || key == "-") && searchEd.Mode() != vimline.ModeInsert {
				rankSelectedTx(key != "-")
				continue
			}
			if views(st)[tab].Kind == "transcripts" && key == "s" && searchEd.Mode() != vimline.ModeInsert {
				txSort = nextTxSort(txSort)
				txStamp = ""
				refreshTx(searchEd.String())
				continue
			}
			if views(st)[tab].Kind == "transcripts" && key == "tab" {
				txRole = nextTxRole(txRole)
				txStamp = ""
				refreshTx(searchEd.String())
				continue
			}
			// List selection navigation while typing in search mode (never delete query text).
			if key == "ctrl-n" || key == "down" {
				if sel < len(rows)-1 {
					sel++
				}
				continue
			}
			if key == "ctrl-p" || key == "up" || key == "ctrl-k" {
				if sel > 0 {
					sel--
				}
				continue
			}
			switch searchEd.Feed(key) {
			case vimline.ActAccept:
				if views(st)[tab].Kind == "transcripts" {
					searching = false
					refreshTx(searchEd.String())
					continue
				}
				if !pointed() {
					break
				}
				if len(rows) > 0 {
					target := rows[sel].PaneID
					lk.release()
					tty.WriteString("\x1b[2J\x1b[H")
					if err := jumpTo(target); err != nil {
						status = "jump: " + err.Error()
						continue
					}
					return 0
				}
			case vimline.ActOut:
				// Level two of the ladder: leave the field, keep the filter.
				searching = false
			case vimline.ActCancel:
				return 0
			case vimline.ActUp:
				if sel > 0 {
					sel--
				}
			case vimline.ActDown:
				if sel < len(rows)-1 {
					sel++
				}
			case vimline.ActFirst:
				sel = 0
			case vimline.ActLast:
				sel = max(0, len(rows)-1)
			case vimline.ActPageUp:
				step := half
				if views(st)[tab].Kind == "transcripts" {
					step = txHalfPage(h)
				}
				sel = moveSel(sel, -step, len(rows))
			case vimline.ActPageDown:
				step := half
				if views(st)[tab].Kind == "transcripts" {
					step = txHalfPage(h)
				}
				sel = moveSel(sel, step, len(rows))
			}
			if views(st)[tab].Kind == "transcripts" {
				refreshTx(searchEd.String())
			} else {
				rebuild()
			}
			continue
		}
		if confirmName != "" && !showHelp {
			switch key {
			case "left", "h":
				confirmSel = cycle(2, confirmSel, -1)
			case "right", "l":
				confirmSel = cycle(2, confirmSel, 1)
			case "enter":
				if confirmSel == 0 {
					v := views(st)[tab]
					if v.Kind != "custom" || st.Tabs[v.Idx].Name != confirmName {
						status = note.post("list changed - review and retry")
					} else {
						st.Tabs = append(st.Tabs[:v.Idx], st.Tabs[v.Idx+1:]...)
						if saveSt(0) {
							status = "deleted " + confirmName
						}
						tab = 0
						rebuild()
					}
				}
				confirmName = ""
			case "esc":
				confirmName = ""
			}
			continue
		}
		if creating && !showHelp {
			saveForm := func() {
				name := strings.TrimSpace(formEd.String())
				if name == "" {
					formField = 0
					formEd.SetMode(vimline.ModeInsert)
					status = "Type a name, then press enter."
					return
				}
				if editing && (editIdx >= len(st.Tabs) || st.Tabs[editIdx].Name != editName) {
					status = note.post("list changed - review and retry")
					creating = false
					editing = false
					return
				}
				ct := customTab{Name: name, Sort: canonicalSort(newSort, ""), Limit: newLimit, Only: newOnly, Where: newWhere}
				created := false
				if editing {
					ct.Fixed = st.Tabs[editIdx].Fixed
					st.Tabs[editIdx] = ct
					status = "saved " + name
				} else {
					st.Tabs = append(st.Tabs, ct)
					status = "created " + name
					created = true
				}
				if saveSt(0) && created {
					tab = 0
					for i, v := range views(st) {
						if v.Kind == "custom" && v.Idx == len(st.Tabs)-1 {
							tab = i
							break
						}
					}
				}
				creating = false
				editing = false
				sel = 0
				rebuild()
			}
			if formField == 0 {
				switch formEd.Feed(key) {
				case vimline.ActAccept:
					saveForm()
				case vimline.ActOut:
					formField = 1
				case vimline.ActCancel:
					creating = false
					editing = false
					status = ""
				case vimline.ActUp:
					formField = 0
				case vimline.ActDown:
					formField = 1
				}
				continue
			}
			switch key {
			case "esc":
				creating = false
				editing = false
				status = ""
			case "enter":
				saveForm()
			case "j", "down":
				if formField < 4 {
					formField++
				}
				status = ""
			case "k", "up":
				if formField > 0 {
					formField--
				}
				status = ""
			case "h", "left":
				newSort, newLimit, newOnly, newWhere = stepFormValue(formField, -1, newSort, newLimit, newOnly, newWhere)
				status = ""
			case "l", "right":
				newSort, newLimit, newOnly, newWhere = stepFormValue(formField, 1, newSort, newLimit, newOnly, newWhere)
				status = ""
			}
			continue
		}
		if views(st)[tab].Kind == "transcripts" {
			if role, ok := txRoleFromKey(key); ok {
				txRole = role
				txStamp = ""
				refreshTx(searchEd.String())
				continue
			}
		}
		// Tab mutations and tab jumps live behind the shared chord dispatcher.
		registerGoChords(tabKeys, st)
		if a, r := tabKeys.Feed(key); r != keys.Pass {
			if r == keys.Consumed {
				if p, hint, ok := tabKeys.Pending(); ok {
					if p == "g" {
						status = "go: " + hint
					} else {
						status = "tab: " + hint
					}
				} else {
					status = ""
				}
				continue
			}
			if a.Name == "goto-top" {
				if a.Count > 0 {
					sel = min(len(rows)-1, max(0, a.Count-1))
				} else {
					sel = 0
				}
				status = ""
				continue
			}
			if idx, ok := strings.CutPrefix(a.Name, "goto:"); ok {
				n, err := strconv.Atoi(idx)
				vs := views(st)
				if err == nil && n >= 0 && n < len(vs) {
					tab = n
					sel = 0
					scrollOffset = 0
					status = viewName(st, vs[n])
					rebuild()
				}
				continue
			}
			v := views(st)[tab]
			switch a.Name {
			case "tab-create":
				creating = true
				editing = false
				editIdx = -1
				formField = 0
				formEd = vimline.New("")
				newSort, newOnly, newWhere, newLimit = "newest", "", "", 20
				status = ""
			case "tab-revise":
				if v.Kind != "custom" {
					break
				}
				ct := st.Tabs[v.Idx]
				creating = true
				editing = true
				editIdx = v.Idx
				editName = ct.Name
				formField = 1
				formEd = vimline.New(ct.Name)
				newSort, newOnly, newWhere, newLimit = canonicalSort(ct.Sort, ct.Dir), ct.Only, ct.Where, ct.Limit
				status = ""
			case "tab-delete":
				if v.Kind != "custom" {
					break
				}
				confirmName = st.Tabs[v.Idx].Name
				confirmSel = 1
			}
			continue
		}
		browseCount := tabKeys.TakeCount()
		switch {
		case key == "esc":
			// esc unwinds one thing per press, the same ladder the field
			// uses: the search words go first, then the status filter, then
			// the picker closes.
			if strings.TrimSpace(searchEd.Text()) != "" {
				searchEd = vimline.New("")
				status = ""
				sel = 0
				rebuild()
				continue
			}
			if stateFilter != "" {
				stateFilter = ""
				status = ""
				sel = 0
				rebuild()
				continue
			}
			return 0 // esc closes from browse mode
		case key == "up":
			if sel > 0 {
				sel--
			}
		case key == "down":
			if sel < len(rows)-1 {
				sel++
			}
		case key == "enter" || (key == "o" && !searching && !showHelp && !showJev && !reminding && !noting && !teaching):
			if !pointed() {
				break
			}
			if dbgEnter := os.Getenv("RECALL_DEBUG"); dbgEnter != "" {
				f, _ := os.OpenFile("/tmp/recall-enter.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
				if f != nil {
					fmt.Fprintf(f, "ENTER tab=%d kind=%s rows=%d sel=%d\n", tab, views(st)[tab].Kind, len(rows), sel)
					if len(rows) > 0 && sel < len(rows) {
						fmt.Fprintf(f, "  target=%s label=%s\n", rows[sel].PaneID, rows[sel].Label)
					}
					f.Close()
				}
			}
			if views(st)[tab].Kind == "transcripts" {
				if len(txHits) == 0 || sel >= len(txHits) {
					status = "search first with /"
					break
				}
				hit := txHits[sel]
				if pane := livePaneForSession(frozen, hit.SessionID); pane != "" {
					tty.WriteString("\x1b[2J\x1b[H")
					if err := jumpTo(pane); err != nil {
						status = err.Error()
						break
					}
					return 0
				}
				lines, err := transcriptLines(hit.SessionID)
				if err != nil {
					status = "session is not open. press f to fork a Pi chat"
					break
				}
				txBrowse = true
				txLines = lines
				txLine = 0
				status = "not open in a pane. f forks Pi. esc back"
				break
			}
			if len(rows) == 0 {
				return 0
			}
			target := rows[sel].PaneID
			lk.release()
			tty.WriteString("\x1b[2J\x1b[H")
			if err := jumpTo(target); err != nil {
				// keep the frame open with the reason instead of failing silently
				status = "jump: " + err.Error()
				continue
			}
			return 0
		case key == "?" && !searching:
			showHelp = true
			helpSel = 0
			helpScrollOffset = 0
			helpSearching = false
			helpEd = vimline.New("")
		case key == "J" && !searching && !showHelp:
			showJev = true
			jevSel = 0
			jevScrollOffset = 0
			jevTyping = false
			jevEd = vimline.New("")
		case (key == "left" || key == "right" || key == "[" || key == "]") && !searching && !showHelp:
			nTabs := len(views(st))
			if nTabs < 1 {
				nTabs = 1
			}
			if key == "left" || key == "[" {
				tab = (tab + nTabs - 1) % nTabs
			} else {
				tab = (tab + 1) % nTabs
			}
			sel = 0
			scrollOffset = 0
			rebuild()
		case (key == "+" || key == "=" || key == "-") && !searching && !showHelp && views(st)[tab].Kind == "transcripts":
			rankSelectedTx(key != "-")
			continue
		case key == "i" && !searching && !showHelp && !showJev && views(st)[tab].Kind == "transcripts":
			if sel < 0 || sel >= len(txHits) {
				break
			}
			teaching = true
			teachField = 0
			teachPref = 0
			teachRow = hitAsRow(txHits[sel])
			teachPriChoice = priorityChoiceIndex(teachRow.PrioritySet, teachRow.Priority)
			teachFeats = teachFeatureChoices(teachRow, st, time.Now().Unix())
			teachFeatSel = 0
			teachHistory = loadPaneHistory(st, teachRow.PaneID, 50)
			teachHistScroll = 0
			teachRank = sel
			teachTotal = len(txHits)
			teachEd = vimline.New("")
			continue
		case key == "s" && !searching && !showHelp && views(st)[tab].Kind == "transcripts":
			txSort = nextTxSort(txSort)
			txStamp = ""
			refreshTx(searchEd.String())
			continue
		case key == "s" && !searching && !showHelp:
			v := views(st)[tab]
			if v.Kind == "inbox" || v.Kind == "later" {
				break
			}
			if sortMode == sortDefault {
				// On Recent, first 's' press jumps directly to Agent recent!
				if v.Kind == "custom" && canonicalSort(st.Tabs[v.Idx].Sort, st.Tabs[v.Idx].Dir) == "newest" {
					sortMode = sortAgentNewest
				} else {
					sortMode = (sortDefault + 1) % sortCount
				}
			} else {
				sortMode = (sortMode + 1) % sortCount
				if sortMode == sortDefault {
					sortMode = sortNewest
				}
			}
			sel = 0
			status = "sort: " + activeSortLabel(st, v, sortMode)
			rebuild()
		case key == "i" && !searching && !showHelp && !showJev:
			if !pointed() {
				break
			}
			if len(rows) > 0 && sel < len(rows) {
				teaching = true
				teachField = 0
				teachPref = 0
				teachRow = rows[sel]
				teachPriChoice = priorityChoiceIndex(teachRow.PrioritySet, teachRow.Priority)
				teachFeats = teachFeatureChoices(teachRow, st, time.Now().Unix())
				teachFeatSel = 0
				teachHistory = loadPaneHistory(st, teachRow.PaneID, 50)
				teachHistScroll = 0
				teachRank = sel
				teachTotal = len(rows)
				teachEd = vimline.New("")
			}
		case key == "p" && !searching && !showHelp && !showJev && !teaching && !prioritizing && !reminding && !noting:
			if !pointed() {
				break
			}
			if views(st)[tab].Kind == "transcripts" {
				break
			}
			if len(rows) > 0 && sel < len(rows) {
				prioritizing = true
				priRow = rows[sel]
				priChoice = priorityChoiceIndex(priRow.PrioritySet, priRow.Priority)
			}
		case (key == " " || key == "space" || (key == "tab" && views(st)[tab].Kind != "transcripts")) && !searching && !showHelp:
			if len(rows) == 0 || sel < 0 || sel >= len(rows) {
				break
			}
			r := rows[sel]
			if r.SubpaneCount == 0 && !r.IsSubpane {
				break
			}
			targetID := r.PaneID
			if r.IsSubpane {
				targetID = r.ParentPaneID
			}
			if targetID != "" {
				expanded := st.toggleExpanded(targetID)
				saveSt(0)
				rebuild()
				rows = visible()
				sel = pinSel(rows, sel, targetID)
				if expanded {
					status = "expanded subpanes"
				} else {
					status = "collapsed subpanes"
				}
			}
		case key == "e" && !searching && !showHelp:
			if !pointed() {
				break
			}
			if len(rows) == 0 {
				break
			}
			r := rows[sel]
			ps := st.ensurePane(r.PaneID)
			now := time.Now().Unix()
			doneID := ""
			if views(st)[tab].Kind == "inbox" || ps.InInbox || inInbox(r, now) {
				ps.Done = true
				ps.DoneAt = now
				ps.ManualBlocked = false
				ps.RemindAt = 0
				ps.SnoozeMode = ""
				ps.SnoozeState = ""
				ps.DoneState = baselineState(liveStatusWord(frozen, r.PaneID))
				st.removeFromInbox(r.PaneID)
				if !r.IsSubpane && r.SubpaneCount > 0 && !st.isExpanded(r.PaneID) {
					for _, subID := range r.SubpaneIDs {
						subPS := st.ensurePane(subID)
						subPS.Done = true
						subPS.DoneAt = now
						subPS.ManualBlocked = false
						subPS.RemindAt = 0
						st.removeFromInbox(subID)
					}
				}
				// e archives. It is neutral, so it does not teach Jev.
				status = "done: " + r.Label + " (z undo)"
				doneID = r.PaneID
			} else {
				ps.Done = false
				st.addToInbox(r.PaneID)
				status = "moved to inbox: " + r.Label
			}
			if saveSt(0) {
				if doneID != "" {
					doneStack = append(doneStack, doneID)
				}
			}
			rebuild()
		case (key == "z" || key == "u") && !searching && !showHelp:
			// z is undo. u stays as the vim alias.
			if len(doneStack) == 0 {
				status = "undo history empty"
				break
			}
			popID := doneStack[len(doneStack)-1]
			doneStack = doneStack[:len(doneStack)-1]
			if st.Panes[popID] == nil {
				status = "cannot undo: pane removed"
				break
			}
			undoDone(st, popID, func() bool { return saveSt(0) })
			status = "undone: " + st.Panes[popID].Label
			rebuild()
		case key == "h" && !searching && !showHelp:
			if !pointed() {
				break
			}
			if len(rows) == 0 {
				break
			}
			reminding = true
			remindAction = 0
			remindSel = 0
			psRemind := st.ensurePane(rows[sel].PaneID)
			remindHas = psRemind.RemindAt > 0
			remindExisting = psRemind.RemindAt
			if psRemind.SnoozeMode == "regardless" {
				remindMode = 1
			} else {
				remindMode = 0
			}
			if remindHas {
				remindField = 0
			} else {
				remindField = 1
			}
			picks := st.getSnoozePicks()
			if len(picks) > 0 {
				remindEd = vimline.New(picks[0])
			} else {
				remindEd = vimline.New("")
			}
			remindPaneID = rows[sel].PaneID
			remindLabel = rows[sel].Label
			status = ""
		case key == "n" && !searching && !showHelp:
			if !pointed() {
				break
			}
			if len(rows) == 0 {
				break
			}
			noting = true
			notePaneID = rows[sel].PaneID
			noteLabel = rows[sel].Label
			noteEd = vimline.New(rows[sel].Note)
			status = ""
		case key == "!" && !searching && !showHelp:
			if !pointed() {
				break
			}
			if len(rows) == 0 {
				break
			}
			r := rows[sel]
			ps := st.ensurePane(r.PaneID)
			ps.ManualBlocked = !ps.ManualBlocked
			if ps.ManualBlocked {
				ps.Done = false
				st.addToInbox(r.PaneID)
				status = "marked blocked: " + r.Label
			} else {
				status = "cleared manual blocked: " + r.Label
			}
			saveSt(0)
			rebuild()
		case key == "/" && !searching:
			searching = true
			searchEd.SetMode(vimline.ModeInsert)
			searchEd.End()
			stateFilter = ""
			sel = 0
		case key == "g" && !searching:
			sel = 0
		case key == "G" && !searching:
			if browseCount > 0 {
				sel = min(len(rows)-1, max(0, browseCount-1))
			} else {
				sel = max(0, len(rows)-1)
			}
		case key == "H" && !searching:
			sel = min(len(rows)-1, scrollOffset)
		case key == "M" && !searching:
			sel = min(len(rows)-1, scrollOffset+vis/2)
		case key == "L" && !searching:
			sel = min(len(rows)-1, max(0, scrollOffset+vis-1))
		case (key == "ctrl-f" || key == "pagedown") && !searching:
			step := vis
			if views(st)[tab].Kind == "transcripts" {
				step = txHalfPage(h) * 2
			}
			sel = moveSel(sel, step, len(rows))
		case (key == "ctrl-b" || key == "pageup") && !searching:
			step := vis
			if views(st)[tab].Kind == "transcripts" {
				step = txHalfPage(h) * 2
			}
			sel = moveSel(sel, -step, len(rows))
		case (key == "j" || key == "down") && !searching:
			n := browseCount
			if n < 1 {
				n = 1
			}
			sel += n
			if sel > len(rows)-1 {
				sel = len(rows) - 1
			}
			if sel < 0 {
				sel = 0
			}
		case (key == "k" || key == "up") && !searching:
			n := browseCount
			if n < 1 {
				n = 1
			}
			sel -= n
			if sel < 0 {
				sel = 0
			}
		case key == "ctrl-n" || (key == "down" && searching):
			if sel < len(rows)-1 {
				sel++
			}
		case key == "ctrl-p" || (key == "up" && searching) || (key == "ctrl-k" && searching):
			if sel > 0 {
				sel--
			}
		case !searching && !showHelp && views(st)[tab].Kind != "transcripts" && (key == "b" || key == "w" || key == "i" || key == "d"):
			stateFilter = map[string]string{"b": "blocked", "w": "working", "i": "idle", "d": "done"}[key]
			searchEd = vimline.New("")
			searching = false
			sel = 0
		case key == "a" && !searching && !showHelp:
			stateFilter = ""
			searchEd = vimline.New("")
			sel = 0
			rebuild()
		case key == "r" && !searching && !showHelp && views(st)[tab].Kind == "transcripts":
			txRole = nextTxRole(txRole)
			txStamp = ""
			refreshTx(searchEd.String())
		case key == "f" && !searching && !showHelp && views(st)[tab].Kind == "transcripts":
			if sel >= 0 && sel < len(txHits) {
				pane, err := forkPiSession(txHits[sel])
				if err != nil {
					status = clip(err.Error(), 80)
				} else {
					status = "forked in " + pane
				}
			}
		case key == "b" && !searching && !showHelp && views(st)[tab].Kind == "transcripts":
			if sel >= 0 && sel < len(txHits) {
				lines, err := transcriptLines(txHits[sel].SessionID)
				if err != nil {
					status = clip(err.Error(), 80)
				} else {
					txBrowse = true
					txLines = lines
					txLine = 0
				}
			}
		case key == "m" && !searching:
			if !pointed() {
				break
			}
			if len(rows) > 0 {
				id := rows[sel].PaneID
				if st.toggleFavorite(id) {
					status = "marked favorite: " + rows[sel].Label
				} else {
					status = "unmarked favorite: " + rows[sel].Label
				}
				saveSt(0)
				rebuild()
			}
		case key == "ctrl-u":
			step := half
			if views(st)[tab].Kind == "transcripts" {
				step = txHalfPage(h)
			}
			sel = moveSel(sel, -step, len(rows))
		case key == "ctrl-d" && !searching:
			step := half
			if views(st)[tab].Kind == "transcripts" {
				step = txHalfPage(h)
			}
			sel = moveSel(sel, step, len(rows))
		case key == "bs":
			if stateFilter != "" {
				stateFilter = ""
				sel = 0
			}
		case key == "q":
			return 0
		}
	}
}

// ---------------------------------------------------------------------------
// entrypoints
// ---------------------------------------------------------------------------

func openPicker() int {
	// Popup is a session modal, like prefix+k: it floats over the current view
	// and does not change the tab layout. Exiting the process dismisses it, so
	// no pane close or tab close is ever issued. The CLI help omits popup, but
	// the 0.9.3 server implements it (width/height are popup-only flags).
	out, err := herdr("plugin", "pane", "open", "--plugin", pluginID, "--entrypoint", "picker", "--placement", "popup", "--width", "95%", "--height", "95%")
	if err != nil {
		msg := err.Error() + " " + string(out)
		if strings.Contains(msg, "a popup pane is already open") || strings.Contains(msg, "ui_busy") {
			// Toggle / dismiss: if a popup is already open or stuck, dismiss it.
			_ = closePopup()
			return 0
		}
		fmt.Fprintf(os.Stderr, "recall: open picker: %v\n", err)
		return 1
	}
	return 0
}

func renderOnce() int {
	st, err := loadStore()
	if err != nil {
		fmt.Fprintf(os.Stderr, "recall: %v\n", err)
		return 1
	}
	snap, err := loadSnapshot()
	if err != nil {
		fmt.Fprintf(os.Stderr, "recall: snapshot: %v\n", err)
		return 1
	}
	fv := vimline.New(os.Getenv("RECALL_QUERY")).View("/", os.Getenv("RECALL_SEARCH") == "1")
	if os.Getenv("RECALL_SEARCH") != "1" {
		fv = vimline.View{Label: "/", Text: os.Getenv("RECALL_QUERY"), Focused: false}
	}
	rows := rowsFor(snap, st, view{Kind: "all"}, sortDefault)
	if fv.Text != "" {
		rows = filterRows(rows, fv.Text)
	}
	sel := 0
	if v := os.Getenv("RECALL_SEL"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			sel = n
		}
	}
	w, h := 80, 24
	if v := os.Getenv("RECALL_W"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			w = n
		}
	}
	if v := os.Getenv("RECALL_H"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			h = n
		}
	}
	os.Stdout.WriteString(renderFrame(rows, sel, 0, fv, os.Getenv("RECALL_STATUS"), w, h, viewNames(st), 0, "both", os.Getenv("RECALL_STATE")))
	return 0
}

func trainTriager() int {
	st, err := loadStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	snap, err := loadSnapshot()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	n := st.fitLocalTriager(collectRows(snap, st), time.Now().Unix())
	if n < 8 {
		fmt.Fprintf(os.Stderr, "not enough labeled rows: %d\n", n)
		return 1
	}
	if err := saveStore(st); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if _, err := writeTriagerExamples(st, collectRows(snap, st), time.Now().Unix()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("local triager fit on %d Jev-labeled rows\n", n)
	if err := refreshGBDT(st); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func refreshGBDT(st *store) error {
	script := trainScriptPath()
	py, err := trainPython()
	if err != nil {
		return err
	}
	cmd := exec.Command(py, script, triagerTrainPath(), triagerModelPath())
	out, err := cmd.CombinedOutput()
	fmt.Print(string(out))
	if err != nil {
		return fmt.Errorf("lightgbm train failed: %w", err)
	}
	st.ensureJev()
	st.Jev.Ranker = "gbdt"
	return saveStore(st)
}

func trainScriptPath() string {
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), "..", "train_triager.py")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return "train_triager.py"
}

func trainPython() (string, error) {
	home, _ := os.UserHomeDir()
	py := filepath.Join(home, ".cache", "herdr-recall-train-venv", "bin", "python")
	if _, err := os.Stat(py); err == nil {
		return py, nil
	}
	return "", fmt.Errorf("lightgbm venv missing at %s", py)
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: herdr-recall <hook|open-picker|picker|record|jump|stats|favorite|render> [args]")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "train-triager":
		os.Exit(trainTriager())
	case "open-picker":
		os.Exit(openPicker())
	case "picker":
		for _, a := range os.Args[2:] {
			if a == "--render" {
				os.Exit(renderOnce())
			}
		}
		os.Exit(runPicker())
	case "hook":
		if len(os.Args) >= 3 && strings.HasSuffix(os.Args[2], ".closed") {
			// Tab or workspace closed: prune closed panes without recording a new visit.
			if err := pruneClosedPanes(); err != nil {
				os.Exit(0)
			}
			os.Exit(0)
		}
		// any focus event: record the currently focused pane
		if _, err := recordFocus(); err != nil {
			// never fail a hook loudly; the pane is still usable
			os.Exit(0)
		}
		os.Exit(0)
	case "record":
		id, err := recordFocus()
		if err != nil {
			fmt.Fprintf(os.Stderr, "recall: record: %v\n", err)
			os.Exit(1)
		}
		fmt.Println(id)
	case "jump":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: herdr-recall jump <pane-id>")
			os.Exit(2)
		}
		if err := jumpTo(os.Args[2]); err != nil {
			fmt.Fprintf(os.Stderr, "recall: %v\n", err)
			os.Exit(1)
		}
	case "stats":
		st, err := loadStore()
		if err != nil {
			fmt.Fprintf(os.Stderr, "recall: %v\n", err)
			os.Exit(1)
		}
		b, _ := json.MarshalIndent(st, "", "  ")
		fmt.Println(string(b))
	case "favorite":
		if len(os.Args) < 3 {
			os.Exit(2)
		}
		lk := &storeLock{}
		if err := lk.acquire(); err != nil {
			fmt.Fprintf(os.Stderr, "recall: %v\n", err)
			os.Exit(1)
		}
		defer lk.release()
		st, err := loadStore()
		if err != nil {
			fmt.Fprintf(os.Stderr, "recall: %v\n", err)
			os.Exit(1)
		}
		added := st.toggleFavorite(os.Args[2])
		if err := saveStore(st); err != nil {
			fmt.Fprintf(os.Stderr, "recall: %v\n", err)
			os.Exit(1)
		}
		if added {
			fmt.Println("favorite added")
		} else {
			fmt.Println("favorite removed")
		}
	case "jev":
		st, err := loadStore()
		if err != nil {
			fmt.Fprintf(os.Stderr, "recall: %v\n", err)
			os.Exit(1)
		}
		if len(os.Args) < 3 {
			// list
			for _, w := range sortedJevWeights(st) {
				fmt.Printf("%+.2f  %s\n", w.value, w.feature)
			}
			if st.Jev != nil {
				fmt.Printf("\nexamples: %d, scored panes: %d\n", st.Jev.Examples, len(st.Jev.Scores))
			}
			os.Exit(0)
		}
		switch os.Args[2] {
		case "reset":
			lk := &storeLock{}
			if err := lk.acquire(); err != nil {
				fmt.Fprintf(os.Stderr, "recall: %v\n", err)
				os.Exit(1)
			}
			defer lk.release()
			st, err = loadStore()
			if err != nil {
				fmt.Fprintf(os.Stderr, "recall: %v\n", err)
				os.Exit(1)
			}
			feature := ""
			if len(os.Args) > 3 {
				feature = os.Args[3]
			}
			st.ensureJev()
			if feature != "" {
				delete(st.Jev.Weights, feature)
			} else {
				st.Jev.Weights = map[string]float64{}
			}
			if err := saveStore(st); err != nil {
				fmt.Fprintf(os.Stderr, "recall: %v\n", err)
				os.Exit(1)
			}
			if feature != "" {
				fmt.Println("cleared:", feature)
			} else {
				fmt.Println("all learnings cleared")
			}
		case "scores":
			if st.Jev != nil {
				for id, sc := range st.Jev.Scores {
					fmt.Printf("%.2f  %s\n", sc, id)
				}
			}
		default:
			fmt.Fprintf(os.Stderr, "usage: herdr-recall jev [reset [feature]|scores]\n")
			os.Exit(2)
		}
	case "render":
		os.Exit(renderOnce())
	default:
		fmt.Fprintf(os.Stderr, "recall: unknown command %q\n", os.Args[1])
		os.Exit(2)
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
