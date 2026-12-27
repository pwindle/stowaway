#!/usr/bin/env python3
"""Reference Stowaway storage plugin: keeps objects as files in a folder.

Settings for the "plugin" storage type:
    command  path to python
    args     ["/path/to/folder.py"]
    config   {"root": "/path/to/folder"}

Protocol (docs/PLUGINS.md): each frame is a 4-byte big-endian header length, a
JSON header, and then, if the header has "size", that many raw bytes.
Nothing but frames may go to stdout. Log to stderr. Python 3.9+, no libraries.
"""
import json
import os
import re
import struct
import sys
import tempfile

inp, out = sys.stdin.buffer, sys.stdout.buffer
root = ""


class Fail(Exception):
    """An error reply. code: not_exist, range, permanent or temporary."""
    def __init__(self, code, message):
        super().__init__(message)
        self.code = code


def read_exact(n):
    data = inp.read(n)  # a buffered read: short only at end of input
    if len(data) != n:
        sys.exit(0)  # the host has gone away
    return data


def send(header, body=b""):
    raw = json.dumps(header).encode()
    out.write(struct.pack(">I", len(raw)) + raw)
    out.write(body)
    out.flush()


def path_of(key):
    # Never trust a key to stay inside the root.
    if not re.fullmatch(r"[a-z0-9._/-]+", key) or any(p in ("", ".", "..") for p in key.split("/")):
        raise Fail("permanent", "invalid key")
    return os.path.join(root, *key.split("/"))


def info(path):
    if not os.path.isfile(path):
        raise Fail("not_exist", "no such object")
    st = os.stat(path)
    return {"size": st.st_size, "mtime": st.st_mtime}


def put(key, data):
    """Atomic: write a temporary file, flush it to disk, then rename it."""
    path = path_of(key)
    os.makedirs(os.path.dirname(path), exist_ok=True)
    # "~" cannot occur in a key, so listings can skip leftover temporaries.
    fd, tmp = tempfile.mkstemp(suffix="~", dir=os.path.dirname(path))
    try:
        with os.fdopen(fd, "wb") as f:
            f.write(data)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, path)
    finally:
        if os.path.exists(tmp):
            os.remove(tmp)


def get(key, offset, length):
    path = path_of(key)
    info(path)
    with open(path, "rb") as f:
        total = os.fstat(f.fileno()).st_size
        if length < 0:
            length = total - offset
        if offset < 0 or length < 0 or offset + length > total:
            raise Fail("range", "range outside the object")
        f.seek(offset)
        data = f.read(length)
    send({"ok": True, "size": len(data), "total": total}, data)


def list_objects(prefix):
    """Send batches, then done. Any error must abort: never skip silently."""
    def stop(error):
        raise error  # os.walk ignores unreadable folders unless told not to

    if not os.path.isdir(root):
        raise Fail("temporary", "storage folder is missing")
    batch = []
    for folder, _, files in os.walk(root, onerror=stop):
        for name in files:
            path = os.path.join(folder, name)
            key = os.path.relpath(path, root).replace(os.sep, "/")
            if not key.startswith(prefix) or name.endswith("~"):
                continue
            try:
                batch.append(dict(info(path), key=key))
            except (Fail, FileNotFoundError):
                continue  # deleted while we were listing
            if len(batch) == 500:
                send({"ok": True, "entries": batch})
                batch = []
    send({"ok": True, "entries": batch, "done": True})


def handle(req, body):
    global root
    op = req["op"]
    if op == "init":
        root = req["config"].get("root", "")
        if not root:
            raise Fail("permanent", 'config needs "root"')
        os.makedirs(root, exist_ok=True)
        send({"ok": True, "protocol": 1, "name": "folder"})
    elif op == "put":
        put(req["key"], body)
        send({"ok": True})
    elif op == "get":
        get(req["key"], req["offset"], req["length"])
    elif op == "stat":
        send({"ok": True, "info": info(path_of(req["key"]))})
    elif op == "list":
        list_objects(req["prefix"])
    elif op == "delete":
        try:
            os.remove(path_of(req["key"]))
        except FileNotFoundError:
            pass  # deleting a missing object succeeds
        send({"ok": True})
    elif op == "close":
        send({"ok": True})
        sys.exit(0)
    else:
        raise Fail("permanent", "unknown operation")


while True:
    request = json.loads(read_exact(struct.unpack(">I", read_exact(4))[0]))
    # Always consume the body before replying.
    payload = read_exact(request.get("size", 0))
    try:
        handle(request, payload)
    except Fail as e:
        send({"ok": False, "code": e.code, "error": str(e)})
    except OSError as e:
        send({"ok": False, "code": "temporary", "error": str(e)})
