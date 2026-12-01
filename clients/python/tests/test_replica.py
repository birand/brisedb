"""Integration tests for brisedb Python ReplicaConn."""

import json
import queue
import socket
import time
import threading

import brisedb
import brisedb.client as client_module
import pytest


# ------------------------------------------------------------------ #
# Helpers
# ------------------------------------------------------------------ #

def wait_for_key(client, key, expected, timeout=2.0):
    """Poll until client.get(key) == expected or raise TimeoutError."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if client.get(key) == expected:
            return
        time.sleep(0.02)
    raise TimeoutError(f"key {key!r} never became {expected!r}")


def run_replica_exchange(monkeypatch, response, consume):
    """Run a replica and a scripted primary over a local socket pair."""
    primary, client_socket = socket.socketpair()
    result = queue.Queue()
    monkeypatch.setattr(client_module, "_connect", lambda *_: client_socket)

    def run():
        try:
            result.put((consume(), None))
        except Exception as exc:
            result.put((None, exc))

    with primary, client_socket:
        primary.settimeout(5)
        thread = threading.Thread(target=run, daemon=True)
        thread.start()
        with primary.makefile("rb") as request:
            assert request.readline() == b"REPLICATE\n"
        primary.sendall(response)
        primary.shutdown(socket.SHUT_WR)
        try:
            value, error = result.get(timeout=5)
        except queue.Empty:
            pytest.fail("replica did not consume the scripted stream")
    if error is not None:
        raise error
    return value


# ------------------------------------------------------------------ #
# Tests
# ------------------------------------------------------------------ #

def test_replica_snapshot(server):
    """Keys written before the replica connects appear in the snapshot."""
    host, port = server
    with brisedb.Client(host, port) as c:
        c.set("snap_a", "1")
        c.set("snap_b", "2")

    with brisedb.ReplicaConn(host, port) as rep:
        # Collect snapshot entries (we know exactly 2 keys)
        entries = {}
        deadline = time.monotonic() + 2.0
        while len(entries) < 2 and time.monotonic() < deadline:
            entry = rep.poll(timeout=0.2)
            if entry is None:
                break
            if entry.op == "SET":
                entries[entry.key] = entry.value

    assert entries.get("snap_a") == "1"
    assert entries.get("snap_b") == "2"


@pytest.mark.parametrize("delivery", ["poll", "iterator", "callback"])
def test_replica_snapshot_larger_than_live_queue(monkeypatch, delivery):
    snapshot_keys = [f"snapshot_{i}" for i in range(4097)]
    expected = [*snapshot_keys, "live"]
    snapshot = "".join(
        "+" + json.dumps({"Type": "SET", "Key": key, "Value": "value"}) + "\n"
        for key in snapshot_keys
    )
    response = (snapshot + '+READY\n+{"Type":"SET","Key":"live","Value":"new"}\n').encode()

    def consume():
        if delivery == "callback":
            keys = []
            finished = threading.Event()

            def on_entry(entry):
                keys.append(entry.key)
                if len(keys) == len(expected):
                    finished.set()

            with brisedb.ReplicaConn(on_entry=on_entry):
                assert finished.wait(timeout=3), "callback did not receive every entry"
            return keys

        with brisedb.ReplicaConn() as replica:
            if delivery == "iterator":
                return [entry.key for entry in replica]
            keys = []
            for _ in expected:
                entry = replica.poll(timeout=2)
                assert entry is not None, "poll timed out before receiving every entry"
                keys.append(entry.key)
            return keys

    assert run_replica_exchange(monkeypatch, response, consume) == expected


def test_replica_rejects_snapshot_without_ready(monkeypatch):
    response = b'+{"Type":"SET","Key":"partial","Value":"value"}\n'

    def consume():
        with pytest.raises(brisedb.BriseDBError, match="before the snapshot was ready"):
            brisedb.ReplicaConn()

    run_replica_exchange(monkeypatch, response, consume)


def test_replica_close_wakes_full_live_queue(monkeypatch):
    entry = b'+{"Type":"SET","Key":"live","Value":"value"}\n'
    final = b'+{"Type":"SET","Key":"overflow","Value":"value"}\n'
    response = b"+READY\n" + entry * 4096 + final
    producer_waiting = threading.Event()
    parse = brisedb.ReplicaConn._parse

    def parse_with_wait_signal(replica, payload):
        parsed = parse(replica, payload)
        if parsed is not None and parsed.key == "overflow":
            wait = replica._condition.wait

            def wait_and_signal(timeout=None):
                producer_waiting.set()
                return wait(timeout)

            replica._condition.wait = wait_and_signal
        return parsed

    monkeypatch.setattr(brisedb.ReplicaConn, "_parse", parse_with_wait_signal)

    def consume():
        with brisedb.ReplicaConn() as replica:
            assert producer_waiting.wait(timeout=3), "live queue never became full"
            replica.close()
            replica._thread.join(timeout=2)
            assert not replica._thread.is_alive(), "live producer remained blocked after close"

    run_replica_exchange(monkeypatch, response, consume)


def test_replica_parses_binary_entry():
    replica = brisedb.ReplicaConn.__new__(brisedb.ReplicaConn)
    replica._json = json
    entry = replica._parse('{"Type":"SET","Key":"binary","Data":"/wCA"}')

    assert entry is not None
    assert entry.key == "binary"
    assert entry.value == b"\xff\x00\x80"


def test_replica_live_entries(server):
    """Writes after the replica connects arrive as live WAL entries."""
    host, port = server

    received = {}
    ready = threading.Event()

    def consume(rep):
        ready.set()
        for entry in rep:
            if entry.op == "SET":
                received[entry.key] = entry.value

    with brisedb.ReplicaConn(host, port) as rep:
        t = threading.Thread(target=consume, args=(rep,), daemon=True)
        t.start()
        ready.wait(timeout=2)

        with brisedb.Client(host, port) as c:
            c.set("live_x", "hello")
            c.set("live_y", "world")

        deadline = time.monotonic() + 2.0
        while time.monotonic() < deadline:
            if "live_x" in received and "live_y" in received:
                break
            time.sleep(0.02)

    assert received.get("live_x") == "hello"
    assert received.get("live_y") == "world"


def test_replica_delete_entry(server):
    """DELETE operations are forwarded as WALEntry with op='DELETE'."""
    host, port = server

    with brisedb.Client(host, port) as c:
        c.set("to_del", "v")

    deletes = []

    with brisedb.ReplicaConn(host, port) as rep:
        # drain snapshot
        entry = rep.poll(timeout=0.5)
        while entry is not None:
            entry = rep.poll(timeout=0.1)

        t = threading.Thread(
            target=lambda: [
                deletes.append(e)
                for e in rep
                if e.op == "DELETE"
            ],
            daemon=True,
        )
        t.start()

        with brisedb.Client(host, port) as c:
            c.delete("to_del")

        deadline = time.monotonic() + 2.0
        while not deletes and time.monotonic() < deadline:
            time.sleep(0.02)

    assert any(e.key == "to_del" for e in deletes)


def test_replica_callback(server):
    """on_entry callback is called for every WAL entry."""
    host, port = server

    received = {}
    done = threading.Event()

    def on_entry(entry):
        if entry.op == "SET":
            received[entry.key] = entry.value
        if len(received) >= 2:
            done.set()

    with brisedb.Client(host, port) as c:
        c.set("cb_1", "a")
        c.set("cb_2", "b")

    rep = brisedb.ReplicaConn(host, port, on_entry=on_entry)
    try:
        done.wait(timeout=2)
    finally:
        rep.close()

    assert received.get("cb_1") == "a"
    assert received.get("cb_2") == "b"


def test_replica_ttl_entry(server):
    """SET entries with a TTL carry a non-zero expires_at."""
    host, port = server

    with brisedb.Client(host, port) as c:
        c.set_ex("ttl_key", "v", 60)

    with brisedb.ReplicaConn(host, port) as rep:
        entry = rep.poll(timeout=2.0)

    assert entry is not None
    assert entry.key == "ttl_key"
    assert entry.expires_at > 0


def test_replica_connection_closes_iterator(server):
    """Closing the ReplicaConn stops the iterator."""
    host, port = server

    rep = brisedb.ReplicaConn(host, port)
    finished = threading.Event()

    def drain():
        for _ in rep:
            pass
        finished.set()

    t = threading.Thread(target=drain, daemon=True)
    t.start()
    time.sleep(0.1)
    rep.close()
    assert finished.wait(timeout=2), "iterator did not stop after close()"
