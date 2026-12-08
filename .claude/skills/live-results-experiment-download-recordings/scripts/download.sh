#!/usr/bin/env bash
# Lists the recordings of the prod backend; with --fetch downloads the complete ones and deletes them on the server.
set -euo pipefail
cd "$(dirname "$0")/../../../.."

dest=src/mockserver/data/archive.d/recordings
scratch=.agents/recordings-download
merge=.claude/skills/live-results-experiment-download-recordings/scripts/merge.py
fetch=0
[ "${1:-}" = "--fetch" ] && fetch=1

url=$(sed -n 's/^RECORDINGS_URL=//p' agents.local.md 2>/dev/null | head -1)
[ -n "$url" ] || { echo "RECORDINGS_URL missing in agents.local.md" >&2; exit 1; }

# the key is only handed to curl, never printed
key_header() {
  if [ -f .agents/recordings-api-key ]; then printf 'Authorization: Bearer %s' "$(cat .agents/recordings-api-key)"
  else printf 'Authorization: Bearer %s' "$(sed -n 's/^RECORDINGS_API_KEY=//p' agents.local.md | head -1)"; fi
}
api() { curl -sS --fail-with-body -H "$(key_header)" "$@"; }
# the list entry of a recording, from a list on stdin
row() { python3 -I -c 'import json,sys; print(next((json.dumps(r,sort_keys=True) for r in json.load(sys.stdin) if r["id"]==sys.argv[1]),""))' "$1"; }
# the query that makes the server delete a recording only while it is as a list entry describes it
unchanged() { python3 -I -c 'import json,sys,urllib.parse; r=json.loads(sys.argv[1]); print(urllib.parse.urlencode({k:r[k] for k in ("bytes","modified")}))' "$1"; }
# puts a copy of $1 at $2, in one step, and reports whether it is there in full
put() { cp "$1" "$2.part" && mv "$2.part" "$2" && cmp -s "$1" "$2"; }

list=$(api "$url/api/recordings")
python3 -I - "$list" <<'P'
import json, sys, datetime, zoneinfo
rows = json.loads(sys.argv[1])
if not rows:
    print("no recordings on the server")
for r in rows:
    t = datetime.datetime.fromisoformat(r["modified"].replace("Z", "+00:00")).astimezone(zoneinfo.ZoneInfo("Europe/Amsterdam"))
    print(f'{r["id"]}  {r["state"]}  {r["bytes"]} bytes  modified {t:%Y-%m-%d %H:%M %Z}')
P
[ "$fetch" = 1 ] || exit 0

mkdir -p "$dest" "$scratch"
python3 -I -c 'import json,sys; [print(r["id"]) for r in json.loads(sys.argv[1]) if r["state"]=="complete"]' "$list" | while read -r id; do
  tmp="$scratch/$id.tar.gz"; target="$dest/$id.tar.gz"
  api -o "$tmp" "$url/api/recordings/$id"
  gzip -t "$tmp" || { echo "$id: download is not a valid archive, kept on the server"; continue; }
  note=downloaded
  source=$tmp
  if [ -f "$target" ] && ! cmp -s "$tmp" "$target"; then
    # a later part of a day that was downloaded before: the local copy gets what it lacks
    source="$scratch/merged-$id.tar.gz"
    python3 -I "$merge" "$target" "$tmp" "$source" ||
      { echo "$id: cannot be combined with the local copy, kept on the server"; continue; }
    note="added to the local copy"
  fi
  if ! cmp -s "$source" "$target" && ! put "$source" "$target"; then
    rm -f "$target.part"
    echo "$id: the local copy could not be written, kept on the server (the download is in $scratch)"; continue
  fi
  [ "$source" = "$tmp" ] || rm -f "$source"
  # a recording that carried on during the download holds more than was downloaded. The server checks that again as it
  # deletes; the look at the list also covers a server that deletes without checking.
  entry=$(printf '%s' "$list" | row "$id")
  if [ "$(api "$url/api/recordings" | row "$id")" != "$entry" ]; then
    echo "$id: changed on the server during the download, kept there"; continue
  fi
  status=$(api -X DELETE -o /dev/null -w '%{http_code}' "$url/api/recordings/$id?$(unchanged "$entry")") || true
  case "$status" in
    204) ;;
    412) echo "$id: changed on the server during the download, kept there"; continue ;;
    *) echo "$id: the server did not delete it (status $status)"; continue ;;
  esac
  rm -f "$tmp"
  echo "$id: $note and deleted on the server"
  sleep 1
done
