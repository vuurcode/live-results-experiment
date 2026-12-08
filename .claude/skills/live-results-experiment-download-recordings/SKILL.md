---
name: live-results-experiment:download-recordings
description: Download the recordings of the production backend into the mockserver archive and remove them from the server. Use when asked to check prod for new recordings, to fetch or download recordings or matches that were not downloaded yet, or to clean up the recordings on the server.
---

# Download the prod recordings

The backend records live competitions (see `docs/backend-configuration.md`, "Recordings") and serves them through
a bearer-protected API. They are kept in `src/mockserver/data/archive.d/recordings/` so the mockserver can replay them.

## Run

```bash
.claude/skills/live-results-experiment-download-recordings/scripts/download.sh          # list only, changes nothing
.claude/skills/live-results-experiment-download-recordings/scripts/download.sh --fetch  # download, verify, then delete on the server
```

The script reads the host from `RECORDINGS_URL` and the key from `RECORDINGS_API_KEY` in `agents.local.md` (gitignored), or
the key from `.agents/recordings-api-key`. It never prints the key.

## Rules it follows

- Only recordings in state `complete` are taken; one still `recording` is left alone by the script. When the list has any recording that is not complete, ask the user what to do with it (wait, download it anyway as a partial copy, or leave it) before finishing, and do nothing to it without the answer.
- Each download goes to a scratch folder in `.agents/`, is checked with `gzip -t`, and is compared with the local copy
  when one exists. A server recording is deleted only after the local copy holds everything in the download, and only
  when its list entry has not changed since before the download. The delete names that entry, so the server also refuses
  one that changed in between.
- A day that gets more replies after it was deleted is a new recording with the same name. `scripts/merge.py` adds it to
  the local copy. When a snapshot of the same name differs, nothing is combined and the server recording is kept.
- Requests with the right key are not rate limited; only wrong or missing keys are (20 a minute). A 429 therefore means the key is wrong or missing.

## Afterwards

- Report what was downloaded, skipped and deleted. Show times (the `modified` field is UTC) in Europe/Amsterdam.
- The server keeps the competitor names; the backend anonymises a recording only when it is downloaded (names become `Competitor <start number>`, ids are hashed). So the download is the only anonymised copy: never copy files out of the server's recordings folder by any other route, and never use a recording from anywhere else in the mockserver data. Older recordings were stored anonymised. Verify every new archive before reporting it done, and change nothing:

  ```bash
  python3 -I - src/mockserver/data/archive.d/recordings/<id>.tar.gz <<'P'
  import json, sys, tarfile
  bad = 0
  with tarfile.open(sys.argv[1]) as t:
      for m in t.getmembers():
          if not m.name.endswith(".json"): continue
          doc = json.load(t.extractfile(m))
          for d in doc.get("distances") or []:
              for r in d.get("races") or []:
                  c = r.get("competitor") or {}
                  for k, v in c.items():
                      if k.lower() in ("name", "firstname", "lastname", "fullname", "middlename", "surname") and v and not str(v).startswith("Competitor"):
                          bad += 1
  print("not anonymised competitor fields:", bad)
  P
  ```

  Anything but 0 is reported to the user (archive name and count, never the names themselves) and the archive is left out of any commit.
- Never put names of real skaters, officials or clubs in commits or messages.
- The new archives are untracked files: stage them by explicit path, and only when asked to commit.
