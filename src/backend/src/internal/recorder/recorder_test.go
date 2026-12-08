package recorder

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readArchive(t *testing.T, b []byte) map[string]string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		out[h.Name] = string(body)
	}
}

// clockedStore returns a store whose clock the test sets.
func clockedStore(t *testing.T, retention time.Duration) (*Store, *time.Time) {
	t.Helper()
	s, err := New(t.TempDir(), retention)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 3, 8, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	return s, &now
}

func TestOnlyChangedRepliesAreKept(t *testing.T) {
	s, now := clockedStore(t, 0)
	r := s.Open("m1")
	r.Add([]byte(`{"a":1}`))
	r.Add([]byte(`{"a":1}`))
	*now = now.Add(time.Second)
	r.Add([]byte(`{"a":2}`))
	infos, _ := s.List()
	if len(infos) != 1 || infos[0].ID != "m1_2026-03-08" || infos[0].State != "recording" || infos[0].Snapshots != 2 {
		t.Fatalf("got %+v", infos)
	}
	// a restart carries on with the latest snapshot as the one to compare with
	s2, _ := New(s.dir, 0)
	s2.now = s.now
	s2.Open("m1").Add([]byte(`{"a":2}`))
	if infos, _ = s2.List(); infos[0].Snapshots != 2 {
		t.Fatalf("an unchanged reply after a restart was stored: %+v", infos)
	}
}

func TestEachDayIsARecordingOfItsOwn(t *testing.T) {
	s, now := clockedStore(t, 0)
	r := s.Open("m1")
	r.Add([]byte(`{"a":1}`))
	*now = now.AddDate(0, 0, 1)
	r.Add([]byte(`{"a":2}`))
	infos, _ := s.List()
	if len(infos) != 2 || infos[0].ID != "m1_2026-03-08" || infos[1].ID != "m1_2026-03-09" || infos[1].State != "recording" {
		t.Fatalf("got %+v", infos)
	}
	var buf bytes.Buffer
	if err := s.Write(&buf, "m1_2026-03-08"); err != nil {
		t.Fatal(err)
	}
	for name := range readArchive(t, buf.Bytes()) {
		if !strings.HasPrefix(name, "m1_2026-03-08/") {
			t.Fatalf("entry %q", name)
		}
	}
}

// A match can be quiet for longer than the settle time and go on after it.
func TestAPackedDayIsRecordedOn(t *testing.T) {
	s, now := clockedStore(t, 0)
	const name = "m1_2026-03-08"
	r := s.Open("m1")
	r.Add([]byte(`{"a":1}`))
	age(t, s, name, 2*time.Hour)
	s.Sweep()

	*now = now.Add(time.Hour)
	r.Add([]byte(`{"a":1}`)) // the reply it was packed with is not stored twice
	r.Add([]byte(`not JSON`))
	r.Connected(1)
	if infos, _ := s.List(); len(infos) != 1 || infos[0].State != "complete" {
		t.Fatalf("unpacked for nothing: %+v", infos)
	}
	*now = now.Add(time.Second)
	r.Add([]byte(`{"a":2}`))
	age(t, s, name, 2*time.Hour)
	s.Sweep()
	var buf bytes.Buffer
	if err := s.Write(&buf, name); err != nil {
		t.Fatal(err)
	}
	if files := readArchive(t, buf.Bytes()); len(files) != 3 { // two snapshots and the client counts
		t.Fatalf("archive holds %v", files)
	}
}

// An interrupted pack or unpack leaves an archive next to a folder with a part of what is in it.
func TestPackingNeverReplacesAnArchiveWithAPartOfIt(t *testing.T) {
	s, now := clockedStore(t, 0)
	const name = "m1_2026-03-08"
	r := s.Open("m1")
	r.Add([]byte(`{"a":1}`))
	*now = now.Add(time.Second)
	r.Add([]byte(`{"a":2}`))
	dir := filepath.Join(s.dir, name)
	first := snapshotNames(dir)[0]
	body, err := os.ReadFile(filepath.Join(dir, first))
	if err != nil {
		t.Fatal(err)
	}
	age(t, s, name, 2*time.Hour)
	s.Sweep()
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, first), body, 0o600); err != nil {
		t.Fatal(err)
	}
	age(t, s, name, 2*time.Hour)

	restarted, _ := New(s.dir, 0)
	restarted.now = s.now
	restarted.Sweep()
	infos, _ := restarted.List()
	if len(infos) != 1 || infos[0].State != "complete" {
		t.Fatalf("got %+v", infos)
	}
	var buf bytes.Buffer
	if err := restarted.Write(&buf, name); err != nil {
		t.Fatal(err)
	}
	if files := readArchive(t, buf.Bytes()); len(files) != 2 {
		t.Fatalf("archive holds %v", files)
	}
}

// A marathon keeps its id when its forwarder comes back, so what comes after a quiet hour belongs to the same day.
func TestAMarathonCarriesOnInADayThatIsPacked(t *testing.T) {
	s, now := clockedStore(t, 0)
	const id = "marathon-20260308-abcd1234"
	const name = id + "_2026-03-08"
	r := s.Open(id)
	r.Add([]byte(`{"a":1}`))
	r.AddMessages("s1", []string{"{ZR}"})
	age(t, s, name, 2*time.Hour)
	s.Sweep()
	if infos, _ := s.List(); len(infos) != 1 || infos[0].State != "complete" {
		t.Fatalf("not packed: %+v", infos)
	}

	*now = now.Add(time.Hour)
	r.AddMessages("s2", []string{"{ZS}"})
	r.Add([]byte(`{"a":2}`))
	infos, _ := s.List()
	if len(infos) != 1 || infos[0].State != "recording" || infos[0].Snapshots != 2 {
		t.Fatalf("got %+v", infos)
	}
	log, err := os.ReadFile(filepath.Join(s.dir, name, logName))
	if err != nil || !strings.Contains(string(log), "{ZR}") || !strings.Contains(string(log), "{ZS}") {
		t.Errorf("log = %q, %v", log, err)
	}
}

// age makes the snapshots of a recording as old as d is on the store's clock.
func age(t *testing.T, s *Store, name string, d time.Duration) {
	t.Helper()
	mt := s.now().Add(-d)
	dir := filepath.Join(s.dir, name)
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		if err := os.Chtimes(filepath.Join(dir, f.Name()), mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(dir, mt, mt); err != nil {
		t.Fatal(err)
	}
}

func TestFolderIsKeptForAnHourAndThenPacked(t *testing.T) {
	s, now := clockedStore(t, 0)
	r := s.Open("m1")
	r.Add([]byte(`{"a":1}`))
	*now = now.Add(time.Second)
	r.Add([]byte(`{"a":2}`))
	s.Finish("m1")
	age(t, s, "m1_2026-03-08", 59*time.Minute)
	s.Sweep()
	if infos, _ := s.List(); infos[0].State != "recording" {
		t.Fatalf("packed too early: %+v", infos)
	}
	// the match is picked up again within the hour: same recording
	*now = now.Add(time.Second)
	s.Open("m1").Add([]byte(`{"a":3}`))
	if infos, _ := s.List(); len(infos) != 1 || infos[0].Snapshots != 3 {
		t.Fatalf("got %+v", infos)
	}
	age(t, s, "m1_2026-03-08", 61*time.Minute)
	s.Sweep()
	infos, _ := s.List()
	if len(infos) != 1 || infos[0].State != "complete" || infos[0].Bytes == 0 {
		t.Fatalf("got %+v", infos)
	}
	if _, err := os.Stat(filepath.Join(s.dir, "m1_2026-03-08")); !os.IsNotExist(err) {
		t.Fatal("the folder of snapshots is still there")
	}
	var buf bytes.Buffer
	if err := s.Write(&buf, "m1_2026-03-08"); err != nil {
		t.Fatal(err)
	}
	if files := readArchive(t, buf.Bytes()); len(files) != 3 {
		t.Fatalf("archive holds %v", files)
	}
}

func TestDownloadOfARecordingThatIsGoing(t *testing.T) {
	s, _ := clockedStore(t, 0)
	s.Open("m1").Add([]byte(`{"a":1}`))
	var buf bytes.Buffer
	if err := s.Write(&buf, "m1_2026-03-08"); err != nil {
		t.Fatal(err)
	}
	if files := readArchive(t, buf.Bytes()); len(files) != 1 {
		t.Fatalf("got %v", files)
	}
}

func TestDeleteAndUnknownNames(t *testing.T) {
	s, now := clockedStore(t, 0)
	r := s.Open("m1")
	r.Add([]byte(`{"a":1}`))
	if err := s.Delete("m1_2026-03-08"); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Second)
	r.Add([]byte(`{"a":2}`)) // the match carries on after the delete; the rest of the day is not stored
	if infos, _ := s.List(); len(infos) != 0 {
		t.Fatalf("got %+v", infos)
	}
	if err := s.Delete("m1_2026-03-08"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
	if err := s.Delete("../x"); !errors.Is(err, ErrBadID) {
		t.Fatalf("got %v", err)
	}
	if err := s.Write(io.Discard, "nope_2026-03-08"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func TestSweepRemovesPastRetention(t *testing.T) {
	s, now := clockedStore(t, 30*24*time.Hour)
	s.Open("m1").Add([]byte(`{"a":1}`))
	age(t, s, "m1_2026-03-08", 2*time.Hour)
	s.Sweep() // packed
	if err := os.Chtimes(s.archive("m1_2026-03-08"), *now, *now); err != nil {
		t.Fatal(err)
	}
	*now = now.AddDate(0, 0, 29)
	s.Sweep()
	if infos, _ := s.List(); len(infos) != 1 {
		t.Fatalf("removed too early: %+v", infos)
	}
	*now = now.AddDate(0, 0, 2)
	s.Sweep()
	if infos, _ := s.List(); len(infos) != 0 {
		t.Fatalf("still there: %+v", infos)
	}
}

func TestANilStoreAndRecordingDoNothing(_ *testing.T) {
	var s *Store
	r := s.Open("m1")
	r.Add([]byte("x"))
	s.Finish("m1")
}

func TestCompetitorsAreAnonymized(t *testing.T) {
	s, _ := clockedStore(t, 0)
	r := s.Open("m1")
	in := `{"name":"Cup Name","distances":[{"id":"d1","name":"500 meter","races":[` +
		`{"id":"r1","heat":1,"competitor":{"id":"c-1","name":"Jan Jansen","startNumber":"3","clubCode":"ABC","category":"M","birth":"x"}},` +
		`{"id":"r2","heat":2,"competitor":{"id":"c-1","name":"Jan Jansen","startNumber":"3","clubCode":"ABC","category":"M","birth":"x"}}]}]}`
	r.Add([]byte(in))
	if !strings.Contains(string(s.Latest("m1")), "Jan Jansen") {
		t.Fatal("the server keeps the names, to serve the final results with")
	}
	for _, packed := range []bool{false, true} {
		if packed {
			age(t, s, "m1_2026-03-08", 2*time.Hour)
			s.Sweep()
		}
		var buf bytes.Buffer
		if err := s.Write(&buf, "m1_2026-03-08"); err != nil {
			t.Fatal(err)
		}
		checkAnonymized(t, readArchive(t, buf.Bytes()))
	}
}

func checkAnonymized(t *testing.T, files map[string]string) {
	t.Helper()
	if len(files) == 0 {
		t.Fatal("empty download")
	}
	for _, got := range files {
		if strings.Contains(got, "Jansen") || strings.Contains(got, "c-1") {
			t.Fatalf("personal data in the recording: %s", got)
		}
		var doc struct {
			Name      string
			Distances []struct {
				Name  string
				Races []struct {
					Competitor map[string]string
				}
			}
		}
		if err := json.Unmarshal([]byte(got), &doc); err != nil {
			t.Fatal(err)
		}
		a, b := doc.Distances[0].Races[0].Competitor, doc.Distances[0].Races[1].Competitor
		if doc.Name != "Cup Name" || doc.Distances[0].Name != "500 meter" || a["clubCode"] != "ABC" || a["startNumber"] != "3" || a["birth"] != "x" {
			t.Fatalf("other data changed: %s", got)
		}
		if a["name"] != "Competitor 3" || a["name"] != b["name"] || a["id"] != b["id"] || a["id"] == "c-1" {
			t.Fatalf("pseudonyms: %v %v", a, b)
		}
	}
}

func TestRepliesThatAreNotJSONAreNotStored(t *testing.T) {
	s, _ := clockedStore(t, 0)
	s.Open("m1").Add([]byte("Jan Jansen"))
	if infos, _ := s.List(); len(infos) != 0 {
		t.Fatalf("got %+v", infos)
	}
}

func TestThePeriodOfTheCompetitionIsKeptWithEachDay(t *testing.T) {
	s, now := clockedStore(t, 0)
	r := s.Open("m1")
	r.SetPeriod("2026-03-08T09:00:00Z", "2026-03-09T17:00:00Z")
	r.Add([]byte(`{"a":1}`))
	*now = now.Add(24 * time.Hour)
	r.Add([]byte(`{"a":1}`)) // the first reply of the next day is stored again, with its own meta file
	want := `{"start":"2026-03-08T09:00:00Z","end":"2026-03-09T17:00:00Z"}`
	for _, name := range []string{"m1_2026-03-08", "m1_2026-03-09"} {
		var buf bytes.Buffer
		if err := s.Write(&buf, name); err != nil {
			t.Fatal(err)
		}
		files := readArchive(t, buf.Bytes())
		if len(files) != 2 || files[name+"/"+metaName] != want {
			t.Fatalf("%s holds %v, want snapshot and %s", name, files, want)
		}
	}
	// a period that changes while the competition is followed is written at the next reply, even an unchanged one
	r.SetPeriod("2026-03-08T09:00:00Z", "2026-03-10T17:00:00Z")
	r.Add([]byte(`{"a":1}`))
	b, err := os.ReadFile(filepath.Join(s.dir, "m1_2026-03-09", metaName))
	if err != nil || !strings.Contains(string(b), "2026-03-10") {
		t.Fatalf("meta file: %q (%v)", b, err)
	}
	// the meta file is not a snapshot
	if infos, _ := s.List(); len(infos) != 2 || infos[0].Snapshots != 1 {
		t.Fatalf("got %+v", infos)
	}
}

func TestTheClientsOfADayAreCountedInATextFile(t *testing.T) {
	s, now := clockedStore(t, 0)
	r := s.Open("m1")
	r.Connected(1) // before the first reply of the day: counted in that day
	r.Add([]byte(`{"a":1}`))
	r.Connected(3)
	r.Connected(2)
	read := func(name string) string {
		var buf bytes.Buffer
		if err := s.Write(&buf, name); err != nil {
			t.Fatal(err)
		}
		return readArchive(t, buf.Bytes())[name+"/"+clientsName]
	}
	if got := read("m1_2026-03-08"); got != "3\n3\n" {
		t.Fatalf("clients file: %q", got)
	}
	*now = now.Add(24 * time.Hour)
	r.Add([]byte(`{"a":1}`))
	r.Connected(1)
	if got := read("m1_2026-03-09"); got != "1\n1\n" {
		t.Fatalf("clients file of the next day: %q", got)
	}
	// the file is not a snapshot
	if infos, _ := s.List(); len(infos) != 2 || infos[0].Snapshots != 1 {
		t.Fatalf("got %+v", infos)
	}
}

func TestLatestIsTheNewestSnapshotOfTheNewestDay(t *testing.T) {
	s, now := clockedStore(t, 0)
	if s.Latest("m1") != nil {
		t.Fatal("a competition without recordings has no latest snapshot")
	}
	rec := s.Open("m1")
	rec.Add([]byte(`{"distances":[{"id":"a"}]}`))
	*now = now.Add(time.Second)
	rec.Add([]byte(`{"distances":[{"id":"b"}]}`))
	s.Open("m10").Add([]byte(`{"distances":[{"id":"other"}]}`)) // an id that only starts the same
	if got := string(s.Latest("m1")); got != `{"distances":[{"id":"b"}]}` {
		t.Fatalf("open folder: %s", got)
	}

	age(t, s, "m1_2026-03-08", 2*time.Hour)
	s.Sweep()
	if got := string(s.Latest("m1")); got != `{"distances":[{"id":"b"}]}` {
		t.Fatalf("packed: %s", got)
	}

	*now = now.Add(24 * time.Hour)
	rec.Add([]byte(`{"distances":[{"id":"c"}]}`))
	if got := string(s.Latest("m1")); got != `{"distances":[{"id":"c"}]}` {
		t.Fatalf("next day: %s", got)
	}
	var none *Store
	if none.Latest("m1") != nil {
		t.Fatal("a nil store has nothing")
	}
}

func TestTheMarathonLogIsKeptAndAnonymizedInDownloads(t *testing.T) {
	s, now := clockedStore(t, 0)
	r := s.Open("marathon-1")
	r.AddMessages("sess", []string{"{D,1,11,,Jane Doe,Acme}", "{S,1,1,1,400,31000,31000,False,1,0}"})
	name := "marathon-1_2026-03-08"
	download := func() string {
		t.Helper()
		var b bytes.Buffer
		if err := s.Write(&b, name); err != nil {
			t.Fatal(err)
		}
		return readArchive(t, b.Bytes())[name+"/marathon.log"]
	}
	want := "2026-03-08T10:00:00.000Z\tsess\t{D,1,11,,Competitor 1,}\n2026-03-08T10:00:00.000Z\tsess\t{S,1,1,1,400,31000,31000,False,1,0}\n"
	if got := download(); got != want {
		t.Errorf("log of a recording that is going = %q", got)
	}
	infos, err := s.List()
	if err != nil || len(infos) != 1 || infos[0].Bytes == 0 || infos[0].State != "recording" {
		t.Fatalf("list = %+v, %v", infos, err)
	}
	// without any snapshot the log is still packed and kept
	*now = now.Add(24 * time.Hour)
	age(t, s, name, 2*time.Hour)
	if err := os.Chtimes(filepath.Join(s.dir, name, "marathon.log"), now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	s.Finish("marathon-1")
	s.Sweep()
	if infos, _ := s.List(); len(infos) != 1 || infos[0].State != "complete" {
		t.Fatalf("after the sweep: %+v", infos)
	}
	if got := download(); got != want {
		t.Errorf("log of a complete recording = %q", got)
	}
}

func TestTheClientCountsOfAPackedDayAreKept(t *testing.T) {
	s, now := clockedStore(t, 0)
	const name = "m1_2026-03-08"
	r := s.Open("m1")
	for i := range 3 {
		r.Connected(i + 1)
	}
	r.Add([]byte(`{"a":1}`))
	age(t, s, name, 2*time.Hour)
	s.Sweep()

	restarted, err := New(s.dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	restarted.now = func() time.Time { return *now }
	again := restarted.Open("m1")
	again.Connected(1)
	again.Add([]byte(`{"a":1}`)) // the unchanged reply leaves the day packed
	*now = now.Add(time.Second)
	again.Add([]byte(`{"a":2}`))
	if got, err := os.ReadFile(filepath.Join(s.dir, name, clientsName)); err != nil || string(got) != "4\n3\n" {
		t.Fatalf("clients = %q, %v", got, err)
	}
}

func TestOnlyAnUnchangedRecordingIsDeletedAsDownloaded(t *testing.T) {
	s, now := clockedStore(t, 0)
	const name = "m1_2026-03-08"
	r := s.Open("m1")
	r.Add([]byte(`{"a":1}`))
	going, _ := s.Info(name)
	if err := s.DeleteUnchanged(name, going.Bytes, going.Modified); !errors.Is(err, ErrChanged) {
		t.Fatalf("one that is going: %v", err)
	}
	age(t, s, name, 2*time.Hour)
	s.Sweep()
	listed, _ := s.Info(name)
	if err := s.DeleteUnchanged(name, listed.Bytes+1, listed.Modified); !errors.Is(err, ErrChanged) {
		t.Fatalf("another size: %v", err)
	}
	if err := s.DeleteUnchanged(name, listed.Bytes, listed.Modified.Add(time.Second)); !errors.Is(err, ErrChanged) {
		t.Fatalf("another time: %v", err)
	}
	r.Add([]byte(`{"a":1}`)) // the day is open again, and still packed
	if err := s.DeleteUnchanged(name, listed.Bytes, listed.Modified); err != nil {
		t.Fatal(err)
	}
	// what comes after is recorded
	*now = now.Add(time.Second)
	r.Add([]byte(`{"a":2}`))
	if infos, _ := s.List(); len(infos) != 1 || infos[0].State != "recording" || infos[0].Snapshots != 1 {
		t.Fatalf("after the delete: %+v", infos)
	}
}
