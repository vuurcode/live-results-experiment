// Package recorder keeps the replies of the live results API for later replay. Each UTC day of a match is a recording
// of its own, named <id>_<date>: a folder of snapshots, one file per reply that differs from the one before (the
// layout the mockserver replays from, named by UTC time so that filename order is time order). A folder stays as it
// is for an hour after its last change, after which Sweep packs it into <name>.tar.gz, which extracts to that same
// layout. A match can be quiet for longer than that and still go on, so a packed day that gets another reply is
// unpacked and recorded on. Recordings older than the retention are removed.
package recorder

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vuurcode/live-results-experiment/backend/internal/marathon"
)

var (
	// ErrNotFound means nothing is stored for the id.
	ErrNotFound = errors.New("no recording with this id")
	// ErrChanged means the recording is not, or no longer, the one the caller described.
	ErrChanged = errors.New("the recording has changed")
	// ErrBadID means the id could not name a recording.
	ErrBadID = errors.New("invalid recording id")

	idRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	// nameRe matches the name of a recording: a competition id, an underscore and a date.
	nameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}_\d{4}-\d{2}-\d{2}$`)
)

const (
	snapshotExt = ".json"
	// metaName is the file next to the snapshots that says when the competition is held. It is not a snapshot, so it
	// does not end in .json, and a replay of the folder leaves it alone.
	metaName = "competition.meta"
	// clientsName is the file next to the snapshots that says how many clients followed the competition that day:
	// the connections made and the most that were connected at once, one number per line. Like the meta file it is
	// no snapshot.
	clientsName = "clients.txt"
	// logName is the file next to the snapshots with the messages of a marathon the backend receives itself (see package
	// marathon), one per line: when it came in, the connection it came over and the message. It is no snapshot, and it is
	// kept also when no snapshot was made, which is when it is needed most.
	logName     = "marathon.log"
	maxLogBytes = 64 << 20 // per day
	archiveExt  = ".tar.gz"
	// snapshotTime names a snapshot: fixed width, so that sorting the names sorts the snapshots in time.
	snapshotTime = "20060102T150405.000Z"
	settle       = time.Hour // how long a folder of snapshots is left alone before it is packed
)

// Store is the folder the recordings live in.
type Store struct {
	dir       string
	retention time.Duration // how long a recording is kept, counted from its last snapshot; 0 keeps them
	now       func() time.Time

	mu     sync.Mutex
	active map[string]*Recording
}

// New returns a store in dir, which is created when missing. Recordings are removed retention after their last
// snapshot (see Sweep).
func New(dir string, retention time.Duration) (*Store, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	return &Store{dir: dir, retention: retention, now: time.Now, active: map[string]*Recording{}}, nil
}

// Info describes one stored recording.
type Info struct {
	ID        string    `json:"id"`
	State     string    `json:"state"` // "recording" while the folder of snapshots is still growing, "complete" once packed
	Snapshots int       `json:"snapshots,omitempty"`
	Bytes     int64     `json:"bytes"`
	Modified  time.Time `json:"modified"`
}

// Recording is the stream of snapshots of one match. A nil Recording ignores everything, so callers need no check.
type Recording struct {
	store *Store
	id    string

	mu      sync.Mutex
	started bool   // whether a day is open: name, day, dir and last are set
	name    string // <id>_<date> of the day being recorded
	day     string
	dir     string
	last    []byte // the latest snapshot, to leave out replies that did not change
	skip    bool   // the day is not recorded: it was deleted, or its archive cannot be unpacked
	sealed  bool   // the day is packed and nothing has come in that it lacks, so there is no folder to write to
	unread  bool   // the counts of the day's clients file are not yet added to connections and peak
	period  []byte // the competition's start and end as they are written to the meta file; nil until they are known
	written []byte // what the meta file of the open day holds

	connections int    // clients connected during the day, counted from the first one the process saw
	peak        int    // most clients connected at once during the day
	clients     string // what the clients file of the open day holds
	counted     string // the day the two counters are for
	closed      atomic.Bool
}

// Open returns the recording of a match, which carries on across restarts and days. It returns nil when recording is
// off. The day is chosen by the replies that come in.
func (s *Store) Open(id string) *Recording {
	if s == nil || !idRe.MatchString(id) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.active[id]; ok {
		return r
	}
	r := &Recording{store: s, id: id}
	s.active[id] = r
	return r
}

func (s *Store) archive(name string) string { return filepath.Join(s.dir, name+archiveExt) }

// openLocked opens the day of a reply that comes in at now, and reports whether it is recorded.
func (r *Recording) openLocked(now time.Time) bool {
	if r.closed.Load() {
		return false
	}
	if day := now.Format(time.DateOnly); !r.started || day != r.day {
		r.begin(day)
	}
	return !r.skip
}

// begin opens the recording of a day.
func (r *Recording) begin(day string) {
	r.name = r.id + "_" + day
	r.day, r.dir = day, filepath.Join(r.store.dir, r.name)
	r.started, r.skip, r.sealed, r.last, r.written, r.clients = true, false, false, nil, nil, ""
	if r.day != r.counted {
		if r.counted != "" { // a later day starts from zero; the first one keeps the clients that came before it
			r.connections, r.peak = 0, 0
		}
		r.counted, r.unread = r.day, true
	}
	if r.store.packed(r.name) {
		r.sealed, r.last = true, r.store.latestOf(r.name+archiveExt)
		return
	}
	r.readClients()
	r.last = latestSnapshot(r.dir)
}

// unsealLocked unpacks the day when it is packed, and reports whether it can be written to.
func (r *Recording) unsealLocked() bool {
	if !r.sealed {
		return true
	}
	if err := r.store.unpack(r.name); err != nil {
		slog.Error("Recording failed, the day cannot be unpacked", "recording", r.name, "err", err)
		r.skip = true
		return false
	}
	r.sealed = false
	r.readClients()
	return true
}

// packed reports whether there is an archive of a recording.
func (s *Store) packed(name string) bool {
	_, err := os.Stat(s.archive(name))
	return err == nil
}

// unpack turns <name>.tar.gz back into the folder it was packed from. The archive is removed last, so that nothing is
// lost when this is interrupted: it is then done again.
func (s *Store) unpack(name string) error {
	f, err := os.Open(s.archive(name))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	dir := filepath.Join(s.dir, name)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return os.Remove(s.archive(name))
		}
		if err != nil {
			return err
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		if err := writeFile(filepath.Join(dir, filepath.Base(h.Name)), b); err != nil {
			return err
		}
	}
}

// SetPeriod records when the competition is held (RFC 3339 start and end, the end may be empty). It is stored in the
// folder of each day next to the snapshots, so a recording says how many days the competition lasts.
func (r *Recording) SetPeriod(start, end string) {
	if r == nil {
		return
	}
	b, err := json.Marshal(struct {
		Start string `json:"start"`
		End   string `json:"end,omitempty"`
	}{start, end})
	if err != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.period = b
}

// Add stores body, without the names of the competitors, when it differs from the snapshot before it. The first reply of a new day opens the next recording.
func (r *Recording) Add(body []byte) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.store.now().UTC()
	if !r.openLocked(now) {
		return
	}
	// stored as it came, so that the final results can be served with the names; a download is anonymised. A reply
	// that cannot be read is not stored at all.
	if !json.Valid(body) {
		slog.Error("Recording failed, reply is not JSON", "competition", r.id)
		return
	}
	if bytes.Equal(body, r.last) {
		r.writeMetaLocked()
		r.writeClientsLocked()
		return
	}
	if !r.unsealLocked() {
		return
	}
	if err := os.MkdirAll(r.dir, 0o750); err != nil {
		slog.Error("Recording failed", "competition", r.id, "err", err)
		return
	}
	name := filepath.Join(r.dir, now.Format(snapshotTime)+snapshotExt)
	// written under another name first, so that a download never reads half a snapshot
	if err := writeFile(name, body); err != nil {
		slog.Error("Recording failed", "competition", r.id, "err", err)
		return
	}
	r.last = append(r.last[:0], body...)
	r.writeMetaLocked()
	r.writeClientsLocked()
}

// AddMessages appends messages of a marathon to the log of the day, as they came over the connection called session. What no
// longer fits in the log is left out.
func (r *Recording) AddMessages(session string, messages []string) {
	if r == nil || len(messages) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.store.now().UTC()
	if !r.openLocked(now) || !r.unsealLocked() {
		return
	}
	var lines bytes.Buffer
	for _, m := range messages {
		fmt.Fprintf(&lines, "%s\t%s\t%s\n", now.Format("2006-01-02T15:04:05.000Z"), session, m)
	}
	if err := appendLog(r.dir, lines.Bytes()); err != nil {
		slog.Error("Recording failed", "competition", r.id, "err", err)
		return
	}
	r.writeMetaLocked()
}

func appendLog(dir string, lines []byte) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, logName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // the recording's own folder
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err == nil && fi.Size()+int64(len(lines)) <= maxLogBytes {
		_, err = f.Write(lines)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// anonymizeLog removes who the competitors are from the log of a marathon.
func anonymizeLog(log []byte) []byte {
	var out bytes.Buffer
	for line := range strings.Lines(string(log)) {
		parts := strings.SplitN(strings.TrimSuffix(line, "\n"), "\t", 3)
		if len(parts) != 3 {
			continue
		}
		fmt.Fprintf(&out, "%s\t%s\t%s\n", parts[0], parts[1], marathon.Anonymize(parts[2]))
	}
	return out.Bytes()
}

// hasLog reports whether the folder of a recording has the log of a marathon.
func hasLog(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, logName))
	return err == nil
}

// Connected counts a client that connected, with the number connected now. The counts go to the clients file of the
// open day; a client that comes before the day's first reply is counted in that day.
func (r *Recording) Connected(active int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed.Load() {
		return
	}
	r.connections++
	r.peak = max(r.peak, active)
	r.writeClientsLocked()
}

// readClients adds the counts a restart left in the clients file of the day, once.
func (r *Recording) readClients() {
	if !r.unread {
		return
	}
	r.unread = false
	b, err := os.ReadFile(filepath.Join(r.dir, clientsName))
	if err != nil {
		return
	}
	var connections, peak int
	if _, err := fmt.Sscanf(string(b), "%d\n%d", &connections, &peak); err == nil {
		r.connections += connections
		r.peak = max(r.peak, peak)
	}
}

// writeClientsLocked writes the counts to the clients file of the open day when they changed.
func (r *Recording) writeClientsLocked() {
	if !r.started || r.skip || r.sealed || r.connections == 0 {
		return
	}
	text := fmt.Sprintf("%d\n%d\n", r.connections, r.peak)
	if text == r.clients {
		return
	}
	if err := os.MkdirAll(r.dir, 0o750); err != nil {
		slog.Error("Recording failed", "competition", r.id, "err", err)
		return
	}
	if err := writeFile(filepath.Join(r.dir, clientsName), []byte(text)); err != nil {
		slog.Error("Recording failed", "competition", r.id, "err", err)
		return
	}
	r.clients = text
}

// writeMetaLocked writes the period to the meta file of the open day when that holds something else.
func (r *Recording) writeMetaLocked() {
	if r.sealed || r.period == nil || bytes.Equal(r.period, r.written) {
		return
	}
	if err := writeFile(filepath.Join(r.dir, metaName), r.period); err != nil {
		slog.Error("Recording failed", "competition", r.id, "err", err)
		return
	}
	r.written = r.period
}

// latestSnapshot reads the newest snapshot of a folder, nil when it has none.
func latestSnapshot(dir string) []byte {
	names := snapshotNames(dir)
	if len(names) == 0 {
		return nil
	}
	b, _ := os.ReadFile(filepath.Join(dir, names[len(names)-1])) //nolint:gosec // the recording's own folder
	return b
}

func writeFile(name string, body []byte) error {
	tmp := name + ".tmp"
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, name)
}

// snapshotNames lists the snapshot files of a folder in time order.
func snapshotNames(dir string) []string {
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), snapshotExt) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

// Finish ends the recording of a match that is over. Its folder is packed by Sweep once it has been idle for an hour.
func (s *Store) Finish(id string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	r := s.active[id]
	delete(s.active, id)
	s.mu.Unlock()
	if r != nil {
		r.closed.Store(true)
	}
}

// pack turns the folder of snapshots of a recording into <name>.tar.gz and removes the folder. A folder without
// snapshots and without the log of a marathon leaves nothing behind.
func (s *Store) pack(name string) error {
	dir := filepath.Join(s.dir, name)
	// A folder next to an archive is what an interrupted pack or unpack leaves: it may hold only a part of the day,
	// so it is made whole before it replaces the archive.
	if s.packed(name) {
		if err := s.unpack(name); err != nil {
			return err
		}
	}
	names := snapshotNames(dir)
	if len(names) == 0 && !hasLog(dir) {
		return os.RemoveAll(dir)
	}
	tmp := s.archive(name) + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640) //nolint:gosec // inside the store, named by a validated name
	if err != nil {
		return err
	}
	err = writeArchive(f, name, dir, names, false)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, s.archive(name)); err != nil {
		return err
	}
	slog.Info("Recording complete", "recording", name, "snapshots", len(names))
	return os.RemoveAll(dir)
}

// anonymizeArchive copies a packed recording to w, replacing who the competitors are in every snapshot.
func anonymizeArchive(w io.Writer, packed io.Reader) error {
	gz, err := gzip.NewReader(packed)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	out, err := gzip.NewWriterLevel(w, gzip.BestCompression)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(out)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		if strings.HasSuffix(h.Name, "/"+logName) {
			b = anonymizeLog(b)
		} else if strings.HasSuffix(h.Name, snapshotExt) {
			if b, err = anonymize(b); err != nil {
				return fmt.Errorf("anonymise %s: %w", h.Name, err)
			}
		}
		h.Size = int64(len(b))
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if _, err := tw.Write(b); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return out.Close()
}

// addExtra adds a file that is no snapshot (the meta or clients file, or the log of a marathon) to the archive, when the
// folder has it.
func addExtra(tw *tar.Writer, dirName, dir, file string, anon bool) error {
	path := filepath.Join(dir, file)
	b, err := os.ReadFile(path) //nolint:gosec // the recording's own folder
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if anon && file == logName {
		b = anonymizeLog(b)
	}
	var mod time.Time
	if fi, err := os.Stat(path); err == nil {
		mod = fi.ModTime()
	}
	if err := tw.WriteHeader(&tar.Header{Name: dirName + "/" + file, Mode: 0o640, Size: int64(len(b)), ModTime: mod}); err != nil {
		return err
	}
	_, err = tw.Write(b)
	return err
}

// writeArchive writes the snapshots as a gzipped tar whose entries are <dirName>/<snapshot>, without who the
// competitors are when anon is set.
func writeArchive(w io.Writer, dirName, dir string, names []string, anon bool) error {
	gz, err := gzip.NewWriterLevel(w, gzip.BestCompression)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(gz)
	for _, name := range names {
		b, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // a name from the recording's own folder
		if err != nil {
			return err
		}
		if anon {
			if b, err = anonymize(b); err != nil {
				return fmt.Errorf("anonymise %s: %w", name, err)
			}
		}
		hdr := &tar.Header{Name: dirName + "/" + name, Mode: 0o640, Size: int64(len(b)), ModTime: modTime(name)}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := tw.Write(b); err != nil {
			return err
		}
	}
	for _, file := range []string{metaName, clientsName, logName} {
		if err := addExtra(tw, dirName, dir, file, anon); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func modTime(name string) time.Time {
	t, err := time.Parse(snapshotTime, strings.TrimSuffix(name, snapshotExt))
	if err != nil {
		return time.Time{}
	}
	return t
}

// List describes every stored recording, by id.
func (s *Store) List() ([]Info, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	out := []Info{}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			continue
		}
		switch {
		case e.IsDir() && nameRe.MatchString(e.Name()):
			out = append(out, s.folderInfo(e.Name(), fi.ModTime()))
		case strings.HasSuffix(e.Name(), archiveExt) && nameRe.MatchString(strings.TrimSuffix(e.Name(), archiveExt)):
			out = append(out, Info{ID: strings.TrimSuffix(e.Name(), archiveExt), State: "complete", Bytes: fi.Size(), Modified: fi.ModTime()})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// folderInfo describes the folder of a recording that was itself changed at modified.
func (s *Store) folderInfo(name string, modified time.Time) Info {
	info := Info{ID: name, State: "recording", Modified: modified}
	add := func(file string) bool {
		fi, err := os.Stat(filepath.Join(s.dir, name, file))
		if err != nil {
			return false
		}
		info.Bytes += fi.Size()
		if fi.ModTime().After(info.Modified) {
			info.Modified = fi.ModTime()
		}
		return true
	}
	for _, n := range snapshotNames(filepath.Join(s.dir, name)) {
		if add(n) {
			info.Snapshots++
		}
	}
	add(logName)
	return info
}

// Latest returns the newest snapshot stored for a competition, over all its days, or nil when there is none. After a
// competition is over this is its final results, which the data source no longer sends. Nothing is returned for a nil
// store.
func (s *Store) Latest(id string) []byte {
	if s == nil || !idRe.MatchString(id) {
		return nil
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil
	}
	// the newest day first: names end in the date
	var names []string
	for _, e := range entries {
		n := strings.TrimSuffix(e.Name(), archiveExt)
		if nameRe.MatchString(n) && len(n) == len(id)+len("_2006-01-02") && strings.HasPrefix(n, id+"_") {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	for _, n := range names {
		if b := s.latestOf(n); b != nil {
			return b
		}
	}
	return nil
}

// latestOf reads the newest snapshot of the folder or the packed file called entry.
func (s *Store) latestOf(entry string) []byte {
	if !strings.HasSuffix(entry, archiveExt) {
		return latestSnapshot(filepath.Join(s.dir, entry))
	}
	f, err := os.Open(filepath.Join(s.dir, entry)) //nolint:gosec // the store's own folder
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil
	}
	tr := tar.NewReader(gz)
	var best string
	var last []byte
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		if !strings.HasSuffix(h.Name, snapshotExt) || h.Name <= best {
			continue
		}
		if b, err := io.ReadAll(io.LimitReader(tr, 64<<20)); err == nil {
			best, last = h.Name, b
		}
	}
	return last
}

// Write sends a recording as a gzipped tar, with the competitors anonymised: the packed file of a complete one, or
// the snapshots so far of one that is still going. It returns ErrNotFound, before writing anything, for a name nothing is stored under.
func (s *Store) Write(w io.Writer, name string) error {
	if !nameRe.MatchString(name) {
		return ErrBadID
	}
	if f, err := os.Open(s.archive(name)); err == nil {
		defer func() { _ = f.Close() }()
		// anonymised in full before anything is sent, so that a failure is not a truncated download
		var buf bytes.Buffer
		if err := anonymizeArchive(&buf, f); err != nil {
			return err
		}
		_, err = buf.WriteTo(w)
		return err
	}
	dir := filepath.Join(s.dir, name)
	names := snapshotNames(dir)
	if len(names) == 0 && !hasLog(dir) {
		return ErrNotFound
	}
	var buf bytes.Buffer
	if err := writeArchive(&buf, name, dir, names, true); err != nil {
		return err
	}
	_, err := buf.WriteTo(w)
	return err
}

// Info describes the recording stored under name.
func (s *Store) Info(name string) (Info, error) {
	if err := s.Exists(name); err != nil {
		return Info{}, err
	}
	infos, err := s.List()
	if err != nil {
		return Info{}, err
	}
	for _, i := range infos {
		if i.ID == name {
			return i, nil
		}
	}
	return Info{}, ErrNotFound
}

// Exists returns ErrBadID for a name that is no recording name and ErrNotFound when nothing is stored under it.
func (s *Store) Exists(name string) error {
	if !nameRe.MatchString(name) {
		return ErrBadID
	}
	for _, p := range []string{s.archive(name), filepath.Join(s.dir, name)} {
		if _, err := os.Stat(p); err == nil {
			return nil
		}
	}
	return ErrNotFound
}

// Delete removes a recording, also one that is still going: the rest of its day is not stored.
func (s *Store) Delete(name string) error {
	if err := s.Exists(name); err != nil {
		return err
	}
	for _, r := range s.recordings() {
		r.mu.Lock()
		if r.started && r.name == name {
			r.skip = true
		}
		r.mu.Unlock()
	}
	if err := os.RemoveAll(filepath.Join(s.dir, name)); err != nil {
		return err
	}
	if err := os.Remove(s.archive(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove archive: %w", err)
	}
	return nil
}

// DeleteUnchanged removes a complete recording that still has the size and the time of last change that List gave for
// it, and returns ErrChanged for one that does not. Unlike Delete it never leaves a part of the day unrecorded: a reply
// that follows starts a new recording.
func (s *Store) DeleteUnchanged(name string, size int64, modified time.Time) error {
	if err := s.Exists(name); err != nil {
		return err
	}
	r := s.Open(competitionOf(name))
	r.mu.Lock() // no reply unpacks the day between the check and the removal
	defer r.mu.Unlock()
	if _, err := os.Stat(filepath.Join(s.dir, name)); !errors.Is(err, os.ErrNotExist) {
		return ErrChanged
	}
	fi, err := os.Stat(s.archive(name))
	if err != nil || fi.Size() != size || !fi.ModTime().Equal(modified) {
		return ErrChanged
	}
	if err := os.Remove(s.archive(name)); err != nil {
		return fmt.Errorf("remove archive: %w", err)
	}
	if r.name == name {
		r.started = false
	}
	return nil
}

// competitionOf is the competition id in the name of a recording.
func competitionOf(name string) string { return name[:len(name)-len("_"+time.DateOnly)] }

// Sweep packs the folders that have not changed for an hour and removes the recordings that are older than the
// retention. It is meant to run regularly.
func (s *Store) Sweep() {
	infos, err := s.List()
	if err != nil {
		slog.Error("Sweeping the recordings failed", "err", err)
		return
	}
	for _, i := range infos {
		if i.State == "recording" && s.now().Sub(i.Modified) > settle {
			s.settleDay(i.ID)
		}
	}
	if s.retention <= 0 {
		return
	}
	infos, _ = s.List()
	for _, i := range infos {
		if s.now().Sub(i.Modified) > s.retention {
			if err := s.Delete(i.ID); err == nil {
				slog.Info("Recording removed (past retention)", "recording", i.ID)
			}
		}
	}
}

// settleDay packs the folder of a recording that is idle. It holds the recording of the match meanwhile, so that no
// reply is added to, and no archive unpacked into, a folder that is being packed.
func (s *Store) settleDay(name string) {
	r := s.Open(competitionOf(name))
	r.mu.Lock()
	defer r.mu.Unlock()
	if !s.idle(name) { // a reply may have come in since the folder was listed
		return
	}
	if r.started && r.name == name {
		r.started = false
	}
	if err := s.pack(name); err != nil {
		slog.Error("Packing the recording failed", "recording", name, "err", err)
	}
}

// idle reports whether the folder of a recording has not changed for the settle time.
func (s *Store) idle(name string) bool {
	fi, err := os.Stat(filepath.Join(s.dir, name))
	return err == nil && fi.IsDir() && s.now().Sub(s.folderInfo(name, fi.ModTime()).Modified) > settle
}

// recordings returns the recordings that are open, so that they can be worked on without holding the store's lock.
func (s *Store) recordings() []*Recording {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Recording, 0, len(s.active))
	for _, r := range s.active {
		out = append(out, r)
	}
	return out
}
