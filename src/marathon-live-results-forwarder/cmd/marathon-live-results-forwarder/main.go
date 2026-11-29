// Command marathon-live-results-forwarder runs next to the timing software and sends its live timing stream to the web server. It is controlled from a page it
// serves to this computer only, which it opens in the browser when it starts.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/vuurcode/live-results-experiment/marathon-live-results-forwarder/internal/forwarder"
	"github.com/vuurcode/live-results-experiment/marathon-live-results-forwarder/internal/lock"
	"github.com/vuurcode/live-results-experiment/marathon-live-results-forwarder/internal/logfile"
	"github.com/vuurcode/live-results-experiment/marathon-live-results-forwarder/internal/settings"
	"github.com/vuurcode/live-results-experiment/marathon-live-results-forwarder/internal/ui"
)

// defaultListen is where the page is served unless -listen names another address.
const defaultListen = "127.0.0.1:50080"

// documentation is where the use of the program is explained, in the repository.
const documentation = "https://github.com/vuurcode/live-results-dashboard/blob/main/docs/marathon-live-results.md"

func main() {
	address := flag.String("listen", defaultListen, "address of the page of the forwarder, this computer only; without this flag another port is taken when this one is not free")
	path := flag.String("config", "", "settings file; the user's configuration folder when empty")
	noBrowser := flag.Bool("no-browser", false, "do not open the page in the browser")
	flag.Parse()
	chosen := false
	flag.Visit(func(f *flag.Flag) { chosen = chosen || f.Name == "listen" })
	if err := run(*address, !chosen, *path, !*noBrowser); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if runtime.GOOS == "windows" { // keep the window of a program that was double clicked
			fmt.Fprintln(os.Stderr, "Press Enter to close.")
			_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		}
		os.Exit(1)
	}
}

// listen listens on address. With anyPort another free port of the same host is taken when that fails, which other
// reports: the port can be in use, or reserved by the system.
func listen(ctx context.Context, address string, anyPort bool) (l net.Listener, other bool, err error) {
	var c net.ListenConfig
	l, err = c.Listen(ctx, "tcp", address)
	if err == nil || !anyPort {
		return l, false, err
	}
	host, _, serr := net.SplitHostPort(address)
	if serr != nil {
		return nil, false, err
	}
	l, err = c.Listen(ctx, "tcp", net.JoinHostPort(host, "0"))
	return l, err == nil, err
}

func run(address string, anyPort bool, path string, browser bool) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil || !settings.IsLoopback(host) {
		return errors.New("-listen must be an address of this computer, such as 127.0.0.1:50080")
	}
	if path == "" {
		if path, err = settings.DefaultPath(); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// before any file is touched: two programs with the same settings would send to one competition and share the files
	held, err := lock.Acquire(strings.TrimSuffix(path, ".json") + ".lock")
	if errors.Is(err, lock.ErrHeld) {
		return errors.New("the forwarder is already running with these settings; use the window it has")
	}
	if err != nil {
		return fmt.Errorf("cannot make sure that the forwarder runs once: %w", err)
	}
	defer func() { _ = held.Close() }()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	l, otherPort, err := listen(ctx, address, anyPort)
	if err != nil {
		return fmt.Errorf("cannot serve the page on %s: %w", address, err)
	}
	logPath := strings.TrimSuffix(path, ".json") + ".log"
	log := slog.New(slog.DiscardHandler)
	if file, err := logfile.Open(logPath); err != nil {
		fmt.Println("Nothing is logged:", err)
		logPath = ""
	} else {
		defer func() { _ = file.Close() }()
		// to the file only: writing to a Windows console waits while text in it is selected
		log = slog.New(slog.NewTextHandler(file, nil))
	}
	log.Info("Started")
	defer log.Info("Stopped")
	f := forwarder.New(forwarder.Timing{}, log)
	page, err := ui.New(f, path)
	if err != nil {
		return fmt.Errorf("cannot read the settings in %s: %w", path, err)
	}
	srv := &http.Server{Handler: page.Handler(), ReadHeaderTimeout: 10 * time.Second}
	link := page.Link("http://" + l.Addr().String())
	if otherPort {
		_, port, _ := net.SplitHostPort(address)
		fmt.Println("Port", port, "is not free; another one is used.")
		log.Info("The default port is not free", "address", l.Addr().String())
	}
	fmt.Print(instructions(link, logPath, browser, runtime.GOOS))
	if browser {
		if err := open(link); err != nil {
			fmt.Println("The browser could not be opened; open the link yourself.")
		}
	}
	go func() {
		<-ctx.Done()
		f.Disconnect()
		_ = srv.Close()
	}()
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	f.Disconnect() // waits until the one that is under way is done
	return nil
}

// instructions tell in the window of the program what to do. browser says that the program opens the link itself.
func instructions(link, logPath string, browser bool, system string) string {
	first := "Open this link in a browser on this computer:"
	if browser {
		first = "A page opens in your browser. If it does not, open this link on this computer:"
	}
	text := "\nMarathon live results forwarder\n\n" +
		"1. " + first + "\n\n   " + link + "\n\n"
	if system == "windows" {
		text += "   To copy it: select it with the mouse and press Enter.\n\n"
	}
	text += "2. On the page, enter the web server and the API key, check the source and click Connect.\n" +
		"3. Keep this window open while sending; you may minimise it. To stop, click Disconnect\n" +
		"   on the page and then close this window.\n\n" +
		"Closed the page? Open the link again. Do not share it: it gives control of the forwarder,\n" +
		"and it changes each time the program starts.\n\n" +
		"Documentation: " + documentation + "\n"
	if logPath != "" {
		text += "\nProblems are noted in: " + logPath + "\n"
	}
	return text
}

// open shows address in the default browser.
func open(address string) error {
	command := []string{"xdg-open"}
	switch runtime.GOOS {
	case "windows":
		command = []string{"rundll32", "url.dll,FileProtocolHandler"}
	case "darwin":
		command = []string{"open"}
	}
	cmd := exec.CommandContext(context.Background(), command[0], append(command[1:], address)...) //nolint:gosec // our own address
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
