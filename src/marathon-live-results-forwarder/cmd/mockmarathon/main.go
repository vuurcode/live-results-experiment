// Command mockmarathon stands in for the source when developing the forwarder and the dashboard: it serves the timing stream of simulated
// mass starts with made-up competitors. A client gets the full status when it connects and then what changes.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"sync"
	"time"
)

const (
	riders    = 12
	lapLength = 400
)

type rider struct {
	laps        int
	total, last int64 // milliseconds
	next        int64 // race time at which the current lap ends
}

type race struct {
	number, totalLaps int
	started           time.Time
	riders            [riders]rider
}

type server struct {
	mu      sync.Mutex
	race    race
	clients map[chan string]bool
}

func newRace(number, totalLaps int) race {
	r := race{number: number, totalLaps: totalLaps, started: time.Now()}
	for i := range r.riders {
		r.riders[i].next = lapTime()
	}
	return r
}

func lapTime() int64 { return 30000 + rand.Int64N(2000) } //nolint:gosec // a simulation

// status is what is sent to a client that connects.
func (r *race) status() []string {
	out := []string{
		fmt.Sprintf("{WI,%d,Mass Start Final %d,Mass Start,Mock Cup,Testville,Women}", 1000+r.number, r.number),
		fmt.Sprintf("{WL,%d,%d}", r.totalLaps, lapLength),
	}
	for i := range r.riders {
		out = append(out, fmt.Sprintf("{D,%d,%d,%d,Competitor %d,}", i+1, i+1, 100000+i, i+1))
	}
	for i := range r.riders {
		if r.riders[i].laps > 0 {
			out = append(out, r.standing(i))
		}
	}
	return out
}

func (r *race) standing(i int) string {
	p, lead := r.riders[i], 0
	for _, o := range r.riders {
		lead = max(lead, o.laps)
	}
	return fmt.Sprintf("{S,%d,%d,%d,%d,%d,%d,False,1,0}", i+1, lead, p.laps, p.laps*lapLength, p.total, p.last)
}

// step lets the race run until now and returns what changed; done when every rider skated all laps.
func (r *race) step(speed float64) (changes []string, done bool) {
	now := int64(float64(time.Since(r.started).Milliseconds()) * speed)
	done = true
	for i := range r.riders {
		p := &r.riders[i]
		for p.laps < r.totalLaps && p.next <= now {
			p.laps++
			p.last, p.total = p.next-p.total, p.next
			p.next += lapTime()
			changes = append(changes, r.standing(i))
		}
		done = done && p.laps >= r.totalLaps
	}
	return changes, done
}

func (s *server) broadcast(messages []string) {
clients:
	for ch := range s.clients {
		for _, m := range messages {
			select {
			case ch <- m:
			default: // a client that does not read loses its connection
				delete(s.clients, ch)
				close(ch)
				continue clients
			}
		}
	}
}

func (s *server) simulate(speed float64, pause time.Duration) {
	var finished time.Time
	for range time.Tick(100 * time.Millisecond) {
		s.mu.Lock()
		changes, done := s.race.step(speed)
		switch {
		case !done:
			finished = time.Time{}
		case finished.IsZero():
			finished = time.Now()
		case time.Since(finished) > pause:
			s.race = newRace(s.race.number+1, s.race.totalLaps)
			changes = s.race.status()
		}
		s.broadcast(changes)
		s.mu.Unlock()
	}
}

func (s *server) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	ch := make(chan string, 1000)
	s.mu.Lock()
	for _, m := range s.race.status() {
		ch <- m
	}
	s.clients[ch] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.clients, ch)
		s.mu.Unlock()
	}()
	for m := range ch {
		if _, err := conn.Write([]byte(m + "\r\n")); err != nil {
			return
		}
	}
}

func main() {
	listen := flag.String("listen", "127.0.0.1:50000", "address to serve the timing stream on")
	speed := flag.Float64("speed", 1, "how many times faster than real time the races run")
	laps := flag.Int("laps", 16, "laps of a race")
	pause := flag.Duration("pause", time.Minute, "time between a finish and the next race")
	flag.Parse()

	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", *listen)
	if err != nil {
		slog.Error("Cannot listen", "err", err)
		os.Exit(1)
	}
	slog.Info("Mock timing stream", "addr", l.Addr().String(), "speed", *speed)
	s := &server{race: newRace(1, *laps), clients: map[chan string]bool{}}
	go s.simulate(*speed, *pause)
	for {
		conn, err := l.Accept()
		if err != nil {
			slog.Error("Accepting failed", "err", err)
			os.Exit(1)
		}
		go s.serve(conn)
	}
}
