// Package hub owns one room per followed competition and decides which clients are let in.
package hub

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/vuurcode/live-results-experiment/backend/internal/catalog"
	"github.com/vuurcode/live-results-experiment/backend/internal/config"
	"github.com/vuurcode/live-results-experiment/backend/internal/fetch"
	"github.com/vuurcode/live-results-experiment/backend/internal/recorder"
	"github.com/vuurcode/live-results-experiment/backend/internal/room"
	"github.com/vuurcode/live-results-experiment/backend/internal/source"
)

var (
	ErrBadCompetitionID = errors.New("invalid or missing competitionId")
	ErrTooManyRooms     = errors.New("too many competitions are being followed")
	ErrQuotaReached     = errors.New("the connection allowance for this period is used up")
	ErrServerFull       = errors.New("too many clients are connected")
	ErrRoomFull         = errors.New("too many clients are following this competition")
	ErrCompetitionEnded = errors.New("the competition is over")
)

// Hub owns one room per competition. A room is created when its first
// client arrives, polls the upstream exactly once per interval no matter how
// many clients follow it, and is torn down shortly after its last client leaves.
type Hub struct {
	cfg    config.Config
	set    *source.Set
	ua     fetch.UserAgent
	client *http.Client
	ctx    context.Context

	// Local serves the competitions the backend receives itself instead of fetching them; nil means there are none.
	// Set it before the hub is used.
	Local Local

	// Ended says whether a competition is over for good; nil means no competition ever is. Set it before the hub is used.
	Ended func(id string) bool

	// Recorder keeps what the followed competitions reply; nil means nothing is recorded. With it, Follow keeps the
	// competitions of today open, so that every recording is complete. Set it before the hub is used.
	Recorder *recorder.Store

	// Period gives the start and end of a competition, which are kept with its recording; nil or false when unknown.
	Period func(id string) (start, end string, ok bool)

	// Now is the clock the connection allowance is counted by.
	Now func() time.Time

	mu    sync.Mutex
	rooms map[string]*room.Room

	// Connections accepted per UTC day over the last quotaDays days, kept in memory only.
	connsPerDay map[string]int
	quotaFull   bool // whether the last connection was refused for the quota, so that is logged once per period
}

// Local is a source of competitions inside the backend.
type Local interface {
	// Claims reports whether the competition with this id is one of this source.
	Claims(id string) bool
	// Document is the competition as the live results API would reply it.
	Document(id string) []byte
}

func (m *Hub) local(id string) bool { return m.Local != nil && m.Local.Claims(id) }

// localURL is what clients are told is the data source of a competition the backend receives itself.
const localURL = "pushed:marathon"

// quotaDays is the length of the rolling window that MaxClients30Days applies to.
const quotaDays = 30

// New returns a hub whose rooms stop fetching when ctx ends.
func New(ctx context.Context, cfg config.Config, set *source.Set, ua fetch.UserAgent) *Hub {
	return &Hub{cfg: cfg, set: set, ua: ua, client: &http.Client{}, ctx: ctx, Now: time.Now, rooms: map[string]*room.Room{}, connsPerDay: map[string]int{}}
}

// Join returns the room for id (creating it and its polling loop if needed)
// with a client already registered in it; from says where a reconnecting client left off, or is nil.
func (m *Hub) Join(id string, from *room.Resume) (*room.Room, *room.Client, error) {
	if !catalog.ValidID(id) {
		return nil, nil, ErrBadCompetitionID
	}
	if m.Ended != nil && m.Ended(id) {
		return nil, nil, ErrCompetitionEnded
	}

	if !m.local(id) {
		m.set.Prepare(m.ctx, id) // outside the lock: it may fetch the competition lists
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.allowanceLeftLocked() { // before a room is opened for the client
		return nil, nil, ErrQuotaReached
	}
	if m.clientTotalLocked() >= m.cfg.MaxClients {
		return nil, nil, ErrServerFull
	}
	r, err := m.openLocked(id)
	if err != nil {
		return nil, nil, err
	}
	if r.ClientCount() >= m.cfg.MaxClientsPerRoom {
		return nil, nil, ErrRoomFull
	}
	if r.IdleTime != nil {
		r.IdleTime.Stop()
		r.IdleTime = nil
	}
	m.countConnectionLocked()
	c := r.Register(from)
	if !m.set.Extra(id) {
		m.Recorder.Open(id).Connected(r.ClientCount())
	}
	return r, c, nil
}

// openLocked returns the room for id, creating it and its polling loop when needed.
func (m *Hub) openLocked(id string) (*room.Room, error) {
	if r, ok := m.rooms[id]; ok {
		return r, nil
	}
	if len(m.rooms) >= m.cfg.MaxCompetitions {
		return nil, ErrTooManyRooms
	}
	local := m.local(id)
	upstream, pace := localURL, m.cfg.DataSourceIntervals
	if local {
		// reading costs the data source nothing, so a new race shows up at once however quiet the marathon was
		pace.NotStarted, pace.Distance, pace.Quiet = pace.MassStart, pace.MassStart, pace.MassStart
	} else {
		var err error
		if upstream, err = m.set.FeedURL(id); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithCancel(m.ctx)
	r := room.New(id, upstream, pace, cancel)
	r.SetHoldFor(m.cfg.HoldFor)
	m.rooms[id] = r
	f := &fetch.Fetcher{URL: upstream, Sink: r, UA: m.ua, Client: m.client, Interval: r.Interval, Log: r.Log}
	if local {
		source := m.Local
		f.Read = func() []byte { return source.Document(id) }
		r.TrustReplies()
	}
	if !m.set.Extra(id) { // the competitions of an extra upstream are generated, so there is nothing to keep
		if rec := m.Recorder.Open(id); rec != nil {
			m.notePeriod(id, rec)
			f.Record = rec.Add
			f.Final = func() []byte { return m.Recorder.Latest(id) }
		}
	}
	go f.Run(ctx)
	slog.Info("Competition opened", "competition", id, "open", len(m.rooms))
	return r, nil
}

// notePeriod hands the recording the period of the competition, when it is known.
func (m *Hub) notePeriod(id string, rec *recorder.Recording) {
	if m.Period == nil {
		return
	}
	if start, end, ok := m.Period(id); ok {
		rec.SetPeriod(start, end)
	}
}

// Follow opens a room for each of ids and keeps it open, with or without clients, until a later call leaves its id
// out: the recording of a competition is complete whether or not anybody watches it. Rooms of extra upstreams, of
// competitions that are over and beyond the room limit are skipped. Without a Recorder it does nothing.
func (m *Hub) Follow(ids []string) {
	if m.Recorder == nil {
		return
	}
	wanted := map[string]bool{}
	for _, id := range ids {
		if m.set.Extra(id) || m.Ended != nil && m.Ended(id) {
			continue
		}
		wanted[id] = true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id := range wanted {
		r, err := m.openLocked(id)
		if err != nil {
			slog.Warn("Competition not followed", "competition", id, "err", err)
			continue
		}
		r.Keep = true
		m.notePeriod(id, m.Recorder.Open(id)) // a competition can be moved or lengthened while it is followed
	}
	for id, r := range m.rooms {
		if r.Keep && !wanted[id] {
			r.Keep = false
			if r.ClientCount() == 0 {
				m.armIdleLocked(r)
			}
		}
	}
}

// WatchFollow follows the competitions that list returns, now and every `every`, until ctx ends.
func (m *Hub) WatchFollow(ctx context.Context, every time.Duration, list func(context.Context) ([]string, error)) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if ids, err := list(ctx); err != nil {
			slog.Warn("Listing the competitions to follow failed", "err", err)
		} else {
			m.Follow(ids)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// allowanceLeftLocked reports whether the rolling allowance of connections has room for one more. It keeps a
// long-running instance within the bandwidth of its plan.
func (m *Hub) allowanceLeftLocked() bool {
	now := m.Now().UTC()
	oldest := now.AddDate(0, 0, -(quotaDays - 1)).Format(time.DateOnly)
	total := 0
	for day, n := range m.connsPerDay {
		if day < oldest {
			delete(m.connsPerDay, day)
			continue
		}
		total += n
	}
	if total >= m.cfg.MaxClients30Days {
		if !m.quotaFull {
			slog.Warn("Connection allowance used up, refusing clients", "limit", m.cfg.MaxClients30Days, "days", quotaDays)
		}
		m.quotaFull = true
		return false
	}
	m.quotaFull = false
	return true
}

// countConnectionLocked books an accepted connection against today.
func (m *Hub) countConnectionLocked() {
	m.connsPerDay[m.Now().UTC().Format(time.DateOnly)]++
}

// clientTotalLocked counts the clients of all rooms.
func (m *Hub) clientTotalLocked() int {
	n := 0
	for _, r := range m.rooms {
		n += r.ClientCount()
	}
	return n
}

// ClientCount is the number of clients of all rooms.
func (m *Hub) ClientCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.clientTotalLocked()
}

// Announce sends a message that is not about one competition to every client of every room.
func (m *Hub) Announce(msg []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rooms {
		r.Notify(msg)
	}
}

// Leave unregisters a client and, once the room is empty, schedules its teardown.
func (m *Hub) Leave(r *room.Room, c *room.Client) {
	r.Unregister(c)

	m.mu.Lock()
	defer m.mu.Unlock()
	if r.ClientCount() > 0 || r.IdleTime != nil {
		return
	}
	m.armIdleLocked(r)
}

// armIdleLocked closes the empty room r after the idle grace. A room whose competition is being recorded stays: it is
// followed until the competition is over. Other rooms (an id that is not live) go, so that clients cannot fill the
// room slots with them.
func (m *Hub) armIdleLocked(r *room.Room) {
	r.IdleTime = time.AfterFunc(m.cfg.IdleGrace, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.rooms[r.ID] != r || r.ClientCount() > 0 {
			return
		}
		if r.Keep {
			m.armIdleLocked(r)
			return
		}
		delete(m.rooms, r.ID)
		r.IdleTime = nil
		r.Cancel()
		slog.Info("Competition closed (no clients)", "competition", r.ID, "open", len(m.rooms))
	})
}

// CloseEnded closes the rooms of competitions that are over, together with their polling loops and clients.
func (m *Hub) CloseEnded() {
	if m.Ended == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, r := range m.rooms {
		if !m.Ended(id) {
			continue
		}
		m.closeLocked(id, r, websocket.StatusPolicyViolation, ErrCompetitionEnded.Error())
		slog.Info("Competition closed (competition over)", "competition", id, "open", len(m.rooms))
		m.Recorder.Finish(id)
	}
}

// closeLocked removes a room, stops its polling loop and disconnects its clients with the given reason.
func (m *Hub) closeLocked(id string, r *room.Room, code websocket.StatusCode, reason string) {
	delete(m.rooms, id)
	if r.IdleTime != nil {
		r.IdleTime.Stop()
		r.IdleTime = nil
	}
	r.Cancel()
	r.End(int(code), reason)
}

// CloseAll closes every room, so that its clients get a close frame and their handlers return.
func (m *Hub) CloseAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, r := range m.rooms {
		m.closeLocked(id, r, websocket.StatusGoingAway, "the server is shutting down")
	}
	m.CloseIdleConnections()
}

// WatchEnded checks every `every` whether open rooms belong to competitions that are over, until ctx ends.
func (m *Hub) WatchEnded(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.CloseEnded()
		}
	}
}

// Room returns the room of a competition, or nil when it is not being followed.
func (m *Hub) Room(id string) *room.Room {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rooms[id]
}

// CloseIdleConnections closes the kept-alive connections to the data source.
func (m *Hub) CloseIdleConnections() { m.client.CloseIdleConnections() }

// RoomCount is the number of competitions being followed.
func (m *Hub) RoomCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.rooms)
}
