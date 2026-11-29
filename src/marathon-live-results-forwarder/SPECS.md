# Specifications: marathon live results forwarder
A small program next to the timing software that sends it to the web server ([docs/marathon-live-results.md](../../docs/marathon-live-results.md)).
Mark a new or changed spec `[ ]` (TODO); once it is built and verified, mark it `[x]`.
Specs are verified by unit tests (`*_test.go`); specs without a test are checked by hand.

## Program
- [x] Go, standard library only; its own module; `./build.sh` builds one self-contained program each for Windows, Linux and macOS (amd64 and arm64) into `dist/`
- [x] Starting it serves its page on `127.0.0.1:50080`, or on another free port when that one is not free; an address given with `-listen` (addresses of this computer only) is used as it is, and the program stops when it cannot be
- [x] The window of the program says what to do: where the link is, what to enter, to keep the window open, how to stop, where the log is and a link to the documentation in the repository
- [x] The page works with the keyboard (focus stays on Connect or Disconnect after using them), without horizontal scrolling at 320px, in light, dark and forced colours (checked by hand in a browser)
- [x] One program at a time runs with the same settings file: a second start stops before touching its files; a crash leaves nothing that blocks the next start (Windows: not run)
- [ ] Starting it opens the page in the browser (`-no-browser` does not): not verified on a desktop

## Settings
- [x] Source host and port (default `localhost` and `50000`), web server and API key (no default), kept in the user's configuration folder (`-config` names another file), readable by that user only
- [x] The API key is only sent over https, plain http being allowed for a server on the same computer; a redirect is not followed; changing the server asks for its key again
- [x] The page is only served when addressed as this computer, every API request needs the key of this start and a matching origin, and the stored key is never sent to the page

## Connection
- [x] Connect checks the web server and the key before connecting to the source; a failure is shown and leaves it disconnected
- [x] Disconnect closes the source first, then sends what is waiting, then tells the server that the marathon ended
- [x] Every message is passed on in order, without the member number of a rider; while the web server cannot be reached the messages wait and sending is retried with a growing pause; a refused key (401) disconnects, while any other refusal, such as a 403, is tried again
- [x] A lost source connection is made again; it is also made again, to get the current state, after the web server restarted and when more messages were waiting than are kept
- [x] While there is nothing to send, the server hears from the forwarder every few seconds as long as the source is connected
- [x] A message starts at the latest `{`, so one that was cut short neither takes the next one with it nor hides a member number
- [x] Telling the server that the marathon ended is retried for as long as disconnecting waits
- [x] Waiting messages are kept in memory only, up to 100,000: no message is written to disk, the record of the race being that of the timing software
- [x] A log file next to the settings, readable by the user only and at most 2 MB, notes connects, disconnects, problems (once while they stay the same), recovery and counts of messages left out or given up; it never has the text of a message or a key
- [x] A damaged settings file is kept aside and the program starts with the defaults; saving waits until the file is on disk
- [ ] Closing the window or the terminal disconnects first: handled for the signals this gives, not verified on a desktop

## Page
- [x] The API of the page takes a key that is new at each start and is only in the link the program shows and opens; the page opened without it says so and does nothing
- [x] A Connect and a Disconnect button of which only the one that applies works, the settings locked while connected, and slim statistics: state of the source and the server, messages and bytes received and sent, messages waiting, messages not delivered (refused by the server, too long, dropped when too many waited, or still waiting at the end), time of the last send, the competition, and the latest problem
