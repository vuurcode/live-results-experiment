# Backend configuration

The limits and timings (`BACKEND_LIVE_RESULTS_INTERVAL_*`, `BACKEND_LIVE_RESULTS_HOLD_SECONDS`, `BACKEND_CATALOG_TTL_SECONDS`, `BACKEND_MAX_COMPETITIONS`, `BACKEND_MAX_CLIENTS`, `BACKEND_MAX_CLIENTS_30_DAYS`, `BACKEND_MAX_CLIENTS_PER_ROOM`, `BACKEND_MAX_CLIENTS_PER_IP`, `BACKEND_CONNECTS_PER_MINUTE`, `BACKEND_CONNECT_BURST`, `BACKEND_IDLE_GRACE_SECONDS`, `BACKEND_DATA_RETENTION_HOURS`) are defined in `src/backend/src/internal/config/limits.conf` and baked into the image when it is built; the defaults below are the values in that file. Setting the variable at run time overrides the baked value.

| Variable | Default | Meaning |
| --- | --- | --- |
| `BACKEND_LIVE_RESULTS_BASE_URL` | `http://localhost:8080` | Base URL (`https://host`) of the live results API, without the path; the backend requests `/Competition?competitionId=<id>`. A trailing `/` is optional. Must not be set to an empty value |
| `BACKEND_MATCH_INFO_BASE_URL` | `BACKEND_LIVE_RESULTS_BASE_URL` | Base URL (`https://host`) of the competition info API, without the path: the venues and today's competitions (`/api/venues`, `/api/competitions`) |
| `BACKEND_EXTRA_BASE_URL` | none | Base URL of a second source serving both the competitions list and the live results, such as the demo mockserver. Its competitions are added to the list and fetched from it; when both sources list an id, the primary wins. Off when empty |
| `BACKEND_LIVE_RESULTS_INTERVAL_NOT_STARTED` | `15` | Seconds between live results requests per competition while no distance is live, or the live one has been skated out by everyone |
| `BACKEND_LIVE_RESULTS_INTERVAL_MASS_START` | `0.5` | The same while a mass start is live |
| `BACKEND_LIVE_RESULTS_INTERVAL_DISTANCE` | `0.5` | The same while any other distance is live. Every wait is spread by ±40%, so 0.5 means 0.3 to 0.7 seconds |
| `BACKEND_LIVE_RESULTS_INTERVAL_QUIET` | `5` | The same while a live distance has had no change for `BACKEND_LIVE_RESULTS_QUIET_AFTER_SECONDS`; the first change brings the live interval back. It never makes a faster interval slower than itself, so the not-started pace stays as it is |
| `BACKEND_LIVE_RESULTS_QUIET_AFTER_SECONDS` | `300` | Seconds without a change in the results before the quiet interval applies |
| `BACKEND_LIVE_RESULTS_HOLD_SECONDS` | `12` | Seconds that replies which go back on what was sent (fewer laps, or a race gone from its distance) are held at least before the results are reset. At least 8 such replies in a row are needed as well; `0` leaves it to that number |
| `BACKEND_VENUE_COUNTRY_CODE` | `NED` | Only venues in this country are listed |
| `BACKEND_VENUE_DISCIPLINE` | `SpeedSkating.LongTrack` | Only venues and competitions of this discipline are listed |
| `BACKEND_CATALOG_TTL_SECONDS` | `300` | Cache time of the competitions list (capped at one hour; venues are refetched at most once a year). Rooms of competitions that ended more than a day ago are closed within a minute |
| `BACKEND_RECORDINGS_DIR` | empty (the image sets `/data/recordings`) | Folder where the replies of the followed competitions are recorded, only while they are live. While it is set, the backend follows every competition of today by itself, also when nobody is connected. Empty: nothing is recorded |
| `BACKEND_RECORDINGS_RETENTION_DAYS` | `30` (baked) | Recordings are removed this many days after their last snapshot |
| `BACKEND_RECORDINGS_API_KEY` | none | Bearer token for the recordings API below. Without it the API is off. Generate one with `openssl rand -hex 32` and set it as a secret |
| `BACKEND_MARATHON_LIVE_RESULTS_API_KEY` | none | Bearer token a [marathon live results forwarder](marathon-live-results.md) sends. Without it no marathons are received. Generate one with `openssl rand -hex 32` and set it as a secret |
| `BACKEND_USER_AGENT` | mirrors the viewer's browser | User-Agent header sent on every request to the data source and catalog. When unset, the most recent inbound User-Agent is mirrored (some sources block Go's default one) |
| `BACKEND_MAX_COMPETITIONS` | `25` | Competitions the backend follows at the same time |
| `BACKEND_MAX_CLIENTS` | `2000` | Viewers allowed at once over all competitions together; more are refused with 503. Sized for the memory and bandwidth of a small instance |
| `BACKEND_MAX_CLIENTS_30_DAYS` | `50000` | Viewer connections accepted in any 30 days (a rolling window kept in memory, emptied by a restart); further ones are refused with 503. Sized for the outbound bandwidth of the hosting plan |
| `BACKEND_MAX_CLIENTS_PER_ROOM` | `1000` | Viewers allowed on one competition at once; further connections are refused with 503 (the page retries with a growing wait) |
| `BACKEND_MAX_CLIENTS_PER_IP` | `10` | Connections one client address may hold at once; further ones are refused with 429 |
| `BACKEND_CONNECTS_PER_MINUTE` | `30` | Connection attempts per minute one client address may average (a token bucket); more are refused with 429 and a `Retry-After`. Refused attempts neither open competitions nor use up `BACKEND_MAX_CLIENTS_30_DAYS` |
| `BACKEND_CONNECT_BURST` | `10` | Connection attempts one client address may make back to back |
| `BACKEND_CORS_ALLOWED_ORIGINS` | _(empty)_ | Comma separated origins (`https://example.com`) whose pages may call the HTTP API from a browser; `*` allows every origin. Empty sends no CORS headers, so only the API's own origin works (the combined image needs none). The websocket is not covered by CORS, see `BACKEND_WEBSOCKET_ALLOWED_ORIGINS` |
| `BACKEND_WEBSOCKET_ALLOWED_ORIGINS` | _(empty)_ | Comma separated origins (`https://example.com`) whose pages may open the websocket, next to the host the connection is made to, which always may. Empty or `*` allows every origin, which suits a frontend that reaches the backend through a proxy that does not keep the host |
| `BACKEND_CLIENT_IP_HEADER` | _(empty)_ | Request header carrying the client address when the backend runs behind a proxy (for example `X-Forwarded-For`, or `Do-Connecting-Ip` on DigitalOcean). Only its last entry is used. Empty uses the address of the connection, which behind a proxy is the proxy itself and would put every viewer in one bucket |
| `BACKEND_IDLE_GRACE_SECONDS` | `30` | Seconds a competition keeps being followed after its last viewer left |
| `BACKEND_DATA_RETENTION_HOURS` | `12` | Hours after a competition's start (after the start of its last day, for a multi-day competition) that its data is served (never before the competition has ended); then its room is closed, its data dropped and the competition leaves the list. `0` keeps it until the day after it ends |
| `BACKEND_LISTEN_ADDR` | `:5000` | Address the backend listens on |

Every response carries `X-Content-Type-Options`, `X-Frame-Options`, `Referrer-Policy`, `Content-Security-Policy` and `Permissions-Policy` headers that lock down a JSON-only service.

In `compose.yml` (prod profile) the variables are read from the optional `.env.prod` and the optional, gitignored `.env.prod.local`, which wins; an empty value means the default above. `COMPOSE_APP_PORT` (default `8888`) is the published port.

## Demo match

The combined image carries the mockserver. With `MOCKSERVER_ENABLED=true` it runs on loopback with one generated match, `mock-match-1`, listed only while its replay runs, restarted `MOCKSERVER_DATA_EXPIRE_AFTER` seconds (default 300) after it has finished, and the backend reads it as its extra source (`BACKEND_EXTRA_BASE_URL`). `POST /api/demo` starts the match unless it is running and answers `{"id": ...}`; the page has no menu item for it. Without the variable the service idles and the backend has only its primary source.

## Recordings

Each UTC day of a competition is a recording of its own, named `<competitionId>_<YYYY-MM-DD>`: a folder with a `.json` file for every reply of the data source that differs from the one before, named by UTC time (`20260301T101502.123Z.json`), the layout the mockserver replays. Only live replies are recorded, plus the one after the last live reply, which carries the final results. The competitions of the demo mockserver are not recorded. A folder is left as it is until it has not changed for an hour, and then packed into `<name>.tar.gz`, which extracts to the same layout (the check runs hourly, so this takes one to two hours). A competition can be quiet for longer than that and go on, so when a packed day gets a reply that differs from its last snapshot, it is unpacked and recorded on; nothing else unpacks it. When a day was downloaded and deleted before that, what comes after is a new recording with the same name. Next to the snapshots, `competition.meta` holds the start and end of the competition as the competitions list gives them (`{"start": "...", "end": "..."}`, RFC 3339), so that a recording of one day of a competition of several days says so. It is not a snapshot, so a replay of the folder leaves it alone. The recording of a [marathon](marathon-live-results.md) also has `marathon.log`, one line per message with its arrival time and connection; it holds the names of the competitors, which the download replaces, and no member numbers. When clients followed the competition that day, `clients.txt` holds two lines: the number of connections made and the most clients connected at once (the count starts at the first connection the backend saw that day and carries on over a restart). It is no snapshot either. The replies are stored as the data source sent them, with the names of the competitors, so that the final results can be served; the download anonymises them: names become `Competitor <start number>` and ids a hash, and the rest of the data is kept as it is, apart from the key order and spacing of the JSON. A reply that is not JSON is not stored. When the data source says a competition is not live and sends no results, which is how it answers once the competition is over, the newest snapshot of the recording is served as its final results (with the competitors named). A competition is recorded while the backend is running and it is one of today's competitions, whether or not a client is connected.

The API needs `Authorization: Bearer <BACKEND_RECORDINGS_API_KEY>` and refuses requests with a wrong or missing key from a client address that makes more than 20 a minute (bursts of 10) with 429; requests with the right key are not limited.

| Request | Answer |
|---|---|
| `GET /api/recordings` | `[{"id", "state": "recording" or "complete", "snapshots" (while recording), "bytes", "modified"}]` |
| `GET /api/recordings/{id}` | the recording as `application/gzip` (a recording still going is packed on the fly) |
| `DELETE /api/recordings/{id}` | `204`; also for one that is still going, the snapshots that follow are not stored. With `?bytes=…&modified=…`, the values the list gave, only a complete recording that still has those is removed (`412` otherwise), and replies that follow start a new recording |
| `PUT /api/competitions/today/{id}` | Adds a competition to today's list by id, also one the match source does not list. The data source is asked right away: `204` when it says the competition is live, `422` when not, `400` for an invalid id. The competition stays listed while it is live and for an hour after it was last live. Served with the key also without `BACKEND_RECORDINGS_DIR` |

```sh
curl -H "Authorization: Bearer $KEY" https://<host>/api/recordings
curl -H "Authorization: Bearer $KEY" -o A.tar.gz https://<host>/api/recordings/<id>
```
