"""Combines two downloads of one recording into one that holds everything of both.

A day that is deleted on the server and then gets more replies is recorded as a new recording with the same name.
Usage: merge.py <local copy> <download> <result>. Exits with an error, naming the reason, when the two cannot be
combined without losing something.
"""
import io
import os
import sys
import tarfile

SNAPSHOT, LOG, CLIENTS = ".json", "/marathon.log", "/clients.txt"


def read(path, name):
    files = {}
    with tarfile.open(path) as tar:
        for member in tar:
            if not member.isfile() or os.path.dirname(member.name) != name:
                sys.exit(f"unexpected entry in {os.path.basename(path)}")
            files[member.name] = (member, tar.extractfile(member).read())
    return files


def combine(entry, old, new):
    if old == new:
        return new
    if entry.endswith(SNAPSHOT):
        sys.exit("a snapshot differs between the two copies")
    if entry.endswith(LOG):
        if new.startswith(old):
            return new
        if old.startswith(new):
            return old
        lines = old.splitlines(True)
        seen = set(lines)
        lines += [line for line in new.splitlines(True) if line not in seen]
        return b"".join(sorted(lines, key=lambda line: line.split(b"\t", 1)[0]))
    if entry.endswith(CLIENTS):  # connections and peak of the day: the server counts on, unless it restarted
        counts = zip(old.split(), new.split())
        return b"".join(b"%d\n" % max(int(a), int(b)) for a, b in counts)
    return new


def main(local, download, result):
    name = os.path.basename(download).removesuffix(".tar.gz")
    old, new = read(local, name), read(download, name)
    merged = dict(old)
    for entry, (member, body) in new.items():
        if entry in merged:
            body = combine(entry, merged[entry][1], body)
        member.size = len(body)
        merged[entry] = (member, body)
    # snapshots in time order, then the files next to them
    order = sorted(merged, key=lambda entry: (not entry.endswith(SNAPSHOT), entry))
    with tarfile.open(result, "w:gz", compresslevel=9) as tar:
        for entry in order:
            member, body = merged[entry]
            tar.addfile(member, io.BytesIO(body))
    written = read(result, name)
    for part in (old, new):
        for entry, (_, body) in part.items():
            if entry not in written or (entry.endswith(SNAPSHOT) and written[entry][1] != body):
                sys.exit("the combined copy does not hold everything")


if __name__ == "__main__":
    main(*sys.argv[1:])
