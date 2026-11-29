# Marathon live results

A competition can also be pushed to the server instead of being polled from the timing source. The **marathon live results forwarder** (`src/marathon-live-results-forwarder`) runs next to the timing software, reads its live timing stream over the local network and sends every message on to the server. The competition appears in the picker with ` · Marathon` after its name, public like the others, and its races are shown as mass starts.

```mermaid
flowchart LR
    T[Timing software] -->|TCP, local network| F[Marathon live results forwarder]
    F -->|HTTPS with an API key| B[Server]
    B -->|WebSocket| C[Viewer]
```

## Setting up

1. Set `BACKEND_MARATHON_LIVE_RESULTS_API_KEY` on the server, as a secret (generate one with `openssl rand -hex 32`).
2. Build the forwarder with `src/marathon-live-results-forwarder/build.sh` and copy the program for the system from `dist/`.
3. Start it. Its window says what to do and shows the link of its page, which also opens in the browser. The page is on port 50080, or on another free port when that one is not free. Only one copy runs with the same settings. On the page, enter the host name of the web server and the API key, adjust the source host and port if the timing stream is elsewhere, and press **Connect**.

**Disconnect** closes the source, sends what is still waiting and marks the competition as over; stopping the program does the same. A competition whose forwarder just goes silent stops being live after a minute.

The page is reachable from the computer itself only, and works only with that link, which changes at each start: whoever has it controls the forwarder. On Linux and macOS, other users of the computer may be able to see the link while the program opens it (in the list of processes); with `-no-browser` the program does not pass it to another process. Administrators, and programs running as the same user, can get at the forwarder and its stored API key.

The forwarder writes no messages to disk. What cannot be sent waits in memory, and is lost when the program stops, when disconnecting gives up on it or when more than 100,000 messages wait; the record of the race is that of the timing software. Lap times that were lost do not come back on the dashboard by themselves: after a reconnect the source gives the current state, without the times of earlier laps. The page counts the messages that were not delivered, and a log file next to the settings (its path is shown in the window) says what happened, without the text of any message.

## What the server keeps

The state of a marathon is kept in memory. After a restart of the server the forwarder connects to its source again to get the current state, which has no times of earlier laps: those show as a dash, as they do when connecting during a race. With recording on, the races that were recorded before the restart stay in the competition, and a race the timing software sends again keeps the recorded riders and laps that it does not contradict; without it only the races the timing software sends again are there. The latter is also so for a restart after the UTC day the marathon started on. A marathon leaves the list after 12 hours of silence, or earlier to make room for another one; when it comes back, the forwarder connects to its source again as after a restart.

With recording on ([backend configuration](backend-configuration.md#recordings)), a marathon is recorded like any competition, together with `marathon.log`, the messages as they arrived, for debugging. Member numbers are never stored, and downloads are anonymised.

## Development

The dev services run the server with the key `dev-marathon-key`. A simulated race and the forwarder:

```sh
cd src/marathon-live-results-forwarder
go run ./cmd/mockmarathon          # serves a simulated race on port 50000
go run ./cmd/marathon-live-results-forwarder    # enter localhost:5000 and dev-marathon-key
```
