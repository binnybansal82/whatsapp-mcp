#!/usr/bin/env python3
"""End-to-end verification suite for whatsapp-bridge and whatsapp-mcp-server.

Drives the real running whatsapp-bridge binary on an ephemeral loopback port,
exercises SQLite WAL concurrency and busy retry, verifies token auth, storage,
vCard backfill, cached media download, and locked-chat exclusion, and writes
native unittest text + JUnit XML reports. Fails closed on any failure, error,
or skipped test.
"""

from __future__ import annotations

import datetime as dt
import importlib.util
import io
import json
import os
import pathlib
import sqlite3
import sys
import threading
import time
import types
import unittest
import urllib.error
import urllib.request
import xml.etree.ElementTree as ET


def _install_requests_shim_if_missing() -> None:
    """Allow importing whatsapp-mcp-server/whatsapp.py when requests is absent."""
    if importlib.util.find_spec("requests") is not None:
        return

    shim = types.ModuleType("requests")

    class RequestException(Exception):
        pass

    class Response:
        def __init__(self, status_code: int, body: bytes) -> None:
            self.status_code = status_code
            self.text = body.decode("utf-8", errors="replace")
            self._body = body

        def json(self):
            return json.loads(self.text)

    def post(url: str, json_body=None, headers=None, timeout=10, **kwargs):
        payload = kwargs.get("json", json_body)
        data = json.dumps(payload).encode("utf-8") if payload is not None else b""
        hdrs = {"Content-Type": "application/json"}
        if headers:
            hdrs.update(headers)
        req = urllib.request.Request(url, data=data, headers=hdrs, method="POST")
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                return Response(resp.status, resp.read())
        except urllib.error.HTTPError as exc:
            return Response(exc.code, exc.read())
        except OSError as exc:
            raise RequestException(str(exc)) from exc

    shim.RequestException = RequestException
    shim.post = post
    sys.modules["requests"] = shim


def _http_request(method: str, url: str, body=None, headers=None, timeout: float = 10.0):
    data = json.dumps(body).encode("utf-8") if body is not None else None
    hdrs = {}
    if data is not None:
        hdrs["Content-Type"] = "application/json"
    if headers:
        hdrs.update(headers)
    req = urllib.request.Request(url, data=data, headers=hdrs, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            return resp.status, dict(resp.headers), resp.read().decode("utf-8", errors="replace")
    except urllib.error.HTTPError as exc:
        return exc.code, dict(exc.headers), exc.read().decode("utf-8", errors="replace")


def _wait_for_status(base_url: str, timeout_s: float = 10.0):
    deadline = time.monotonic() + timeout_s
    last_err = ""
    while time.monotonic() < deadline:
        try:
            code, hdrs, raw = _http_request("GET", f"{base_url}/api/status", timeout=2.0)
            if code == 200:
                return code, hdrs, raw
            last_err = f"HTTP {code}: {raw}"
        except OSError as exc:
            last_err = str(exc)
        time.sleep(0.05)
    raise AssertionError(f"bridge /api/status did not become ready within {timeout_s}s: {last_err}")


def _assert_isolation() -> dict[str, str]:
    scratch = os.path.realpath(os.environ["VERIFY_SCRATCH_DIR"])
    evidence = os.path.realpath(os.environ["VERIFY_EVIDENCE_DIR"])
    repo_root = os.path.realpath(os.environ["VERIFY_REPO_ROOT"])
    store_dir = os.path.realpath(os.environ["WHATSAPP_STORE_DIR"])
    db_path = os.path.realpath(os.environ["WHATSAPP_MESSAGES_DB_PATH"])
    home_dir = os.path.realpath(os.environ["HOME"])
    bridge_env = os.path.realpath(os.environ["WHATSAPP_BRIDGE_ENV"])
    base_url = os.environ["VERIFY_BASE_URL"]

    for name, path in [
        ("HOME", home_dir),
        ("WHATSAPP_STORE_DIR", store_dir),
        ("WHATSAPP_MESSAGES_DB_PATH", db_path),
        ("WHATSAPP_BRIDGE_ENV", bridge_env),
    ]:
        if not path.startswith(scratch + os.sep) and path != scratch:
            raise RuntimeError(f"Isolation violation: {name}={path} is outside scratch {scratch}")
        if "binny-whatsapp" in path:
            raise RuntimeError(f"Isolation violation: {name} references live binny-whatsapp path")
    if not base_url.startswith("http://127.0.0.1:"):
        raise RuntimeError(f"Isolation violation: base_url must be loopback, got {base_url}")
    port = int(base_url.rsplit(":", 1)[1])
    if port in (8080, 8081) or port <= 0:
        raise RuntimeError(f"Isolation violation: port must be ephemeral (not 8080/8081), got {port}")

    return {
        "scratch": scratch,
        "evidence": evidence,
        "repo_root": repo_root,
        "store_dir": store_dir,
        "db_path": db_path,
        "bridge_env": bridge_env,
        "base_url": base_url,
        "token": os.environ["BRIDGE_TOKEN"],
        "expected_commit": os.environ["VERIFY_EXPECTED_COMMIT"],
    }


ENV = {}
WA_MOD = None


def _seed_synthetic_data(db_path: str, store_dir: str) -> dict[str, str]:
    now = dt.datetime.now(dt.timezone.utc).replace(microsecond=0)
    t_old = (now - dt.timedelta(minutes=30)).isoformat(sep=" ")
    t_mid = (now - dt.timedelta(minutes=20)).isoformat(sep=" ")
    t_recent = (now - dt.timedelta(minutes=10)).isoformat(sep=" ")
    t_latest = (now - dt.timedelta(minutes=5)).isoformat(sep=" ")

    alice_jid = "15550100101@s.whatsapp.net"
    bob_jid = "15550100202@s.whatsapp.net"
    group_jid = "120363000000009999@g.us"
    locked_jid = "15550100999@s.whatsapp.net"
    locked_sentinel = "LOCKED_SECRET_SENTINEL_7741"
    vcard_content = "[Contact] Alice Example | Tel: +1 555-010-0101 | Email: alice@example.com"

    conn = sqlite3.connect(db_path, timeout=15.0)
    try:
        conn.execute("PRAGMA foreign_keys=ON")
        conn.execute("PRAGMA busy_timeout=15000")
        chats = [
            (alice_jid, "Alice Synthetic", t_latest, 0),
            (bob_jid, "Bob Synthetic", t_mid, 0),
            (group_jid, "Synthetic Padel Group", t_recent, 0),
            (locked_jid, "Locked Vault Contact", t_latest, 1),
        ]
        conn.executemany(
            "INSERT OR REPLACE INTO chats (jid, name, last_message_time, locked) VALUES (?, ?, ?, ?)",
            chats,
        )
        messages = [
            ("msg-a1", alice_jid, "15550100101", "Earlier ping from Alice", t_old, 0, "", "", "", None, None, None, 0),
            ("msg-a2", alice_jid, "self-user", "Reply from me to Alice", t_mid, 1, "", "", "", None, None, None, 0),
            ("msg-a3", alice_jid, "15550100101", "Follow up question from Alice", t_latest, 0, "", "", "", None, None, None, 0),
            ("msg-vcard", alice_jid, "15550100101", vcard_content, t_recent, 0, "vcard", "", "", None, None, None, 0),
            ("msg-media", alice_jid, "15550100101", "Cached file caption", t_recent, 0, "document", "cached_note.txt", "", None, None, None, 0),
            ("msg-b1", bob_jid, "15550100202", "Hello from Bob", t_mid, 0, "", "", "", None, None, None, 0),
            ("msg-g1", group_jid, "self-user", "Count me in for padel", t_mid, 1, "", "", "", None, None, None, 0),
            ("msg-g2", group_jid, "15550100202", "Court booked at 7pm", t_recent, 0, "", "", "", None, None, None, 0),
            ("msg-lock1", locked_jid, "15550100999", f"Private note {locked_sentinel}", t_latest, 0, "", "", "", None, None, None, 0),
        ]
        conn.executemany(
            """INSERT OR REPLACE INTO messages
               (id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)""",
            messages,
        )
        conn.commit()
    finally:
        conn.close()

    media_dir = pathlib.Path(store_dir) / alice_jid
    media_dir.mkdir(parents=True, exist_ok=True)
    cached_file = media_dir / "cached_note.txt"
    cached_file.write_text("synthetic cached attachment payload\n", encoding="utf-8")

    return {
        "alice_jid": alice_jid,
        "bob_jid": bob_jid,
        "group_jid": group_jid,
        "locked_jid": locked_jid,
        "locked_sentinel": locked_sentinel,
        "vcard_content": vcard_content,
        "cached_file": str(cached_file.resolve()),
    }


class BridgeVerificationTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        _wait_for_status(ENV["base_url"])
        cls.seed = _seed_synthetic_data(ENV["db_path"], ENV["store_dir"])

    def test_01_status_endpoint_and_commit(self) -> None:
        code, hdrs, raw = _http_request("GET", f"{ENV['base_url']}/api/status")
        self.assertEqual(code, 200, raw)
        content_type = {k.lower(): v for k, v in hdrs.items()}.get("content-type", "")
        self.assertIn("application/json", content_type)
        body = json.loads(raw)
        for key in ("ok", "connected", "logged_in", "jid", "commit"):
            self.assertIn(key, body)
        self.assertEqual(body["commit"], ENV["expected_commit"])
        self.assertFalse(body["ok"])
        self.assertFalse(body["connected"])
        self.assertFalse(body["logged_in"])
        pathlib.Path(ENV["evidence"], "status.json").write_text(
            json.dumps(body, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )

    def test_02_token_auth_boundary(self) -> None:
        protected = [
            ("/api/send", {"recipient": self.seed["alice_jid"], "message": "x"}),
            ("/api/download", {"message_id": "msg-media", "chat_jid": self.seed["alice_jid"]}),
            ("/api/refetch-caption", {"messages": [{"chat_jid": self.seed["alice_jid"], "message_id": "msg-a1"}]}),
            ("/api/backfill-vcard", {"targets": [{"chat_jid": self.seed["alice_jid"], "message_id": "msg-vcard"}]}),
        ]
        for path, payload in protected:
            for bad_headers in ({}, {"X-Bridge-Token": "wrong-token"}, {"X-Other": ENV["token"]}):
                code, _, raw = _http_request("POST", f"{ENV['base_url']}{path}", body=payload, headers=bad_headers)
                self.assertEqual(code, 401, f"{path} with {bad_headers}: {raw}")
                self.assertEqual(json.loads(raw), {"success": False, "message": "unauthorized"})

        for header_name in ("X-Bridge-Token", "X-Inbox-Live-Token"):
            code, _, raw = _http_request(
                "POST",
                f"{ENV['base_url']}/api/send",
                body={},
                headers={header_name: ENV["token"]},
            )
            self.assertEqual(code, 400, f"{header_name} should pass auth to validation, got {code}: {raw}")

        # Verify Python MCP _bridge_headers reads isolated env and synthetic bridge.env only.
        self.assertEqual(WA_MOD._bridge_headers(), {"X-Bridge-Token": ENV["token"]})
        saved = os.environ.pop("BRIDGE_TOKEN", None)
        try:
            self.assertEqual(WA_MOD._bridge_headers(), {"X-Bridge-Token": ENV["token"]})
        finally:
            if saved is not None:
                os.environ["BRIDGE_TOKEN"] = saved

    def test_03_sqlite_wal_pragmas_and_concurrency(self) -> None:
        self.assertFalse(
            (pathlib.Path(ENV["store_dir"]) / "whatsapp.db").exists(),
            "offline mode must never create whatsapp.db",
        )
        conn = sqlite3.connect(ENV["db_path"], timeout=15.0)
        try:
            journal_mode = conn.execute("PRAGMA journal_mode").fetchone()[0]
            cols = [row[1] for row in conn.execute("PRAGMA table_info(chats)").fetchall()]
            tables = sorted(
                row[0] for row in conn.execute("SELECT name FROM sqlite_master WHERE type='table'").fetchall()
            )
        finally:
            conn.close()

        self.assertEqual(journal_mode.lower(), "wal")
        self.assertIn("locked", cols)
        self.assertIn("chats", tables)
        self.assertIn("messages", tables)
        pathlib.Path(ENV["evidence"], "db-pragmas.txt").write_text(
            f"db_path={ENV['db_path']}\njournal_mode={journal_mode}\ntables={','.join(tables)}\nchats_cols={','.join(cols)}\n",
            encoding="utf-8",
        )

        # Concurrent readers (MCP + bridge HTTP) and writers on WAL DB.
        errors: list[Exception] = []
        now_str = dt.datetime.now(dt.timezone.utc).replace(microsecond=0).isoformat(sep=" ")

        def writer(idx: int) -> None:
            try:
                c = sqlite3.connect(ENV["db_path"], timeout=15.0)
                c.execute("PRAGMA busy_timeout=15000")
                for n in range(10):
                    c.execute(
                        "INSERT OR REPLACE INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES (?, ?, ?, ?, ?, 0)",
                        (f"wal-{idx}-{n}", self.seed["bob_jid"], "15550100202", f"wal-msg-{idx}-{n}", now_str),
                    )
                    c.commit()
                c.close()
            except Exception as exc:
                errors.append(exc)

        def mcp_reader() -> None:
            try:
                for _ in range(10):
                    chats = WA_MOD.list_chats(limit=20)
                    self.assertTrue(len(chats) >= 3)
            except Exception as exc:
                errors.append(exc)

        def http_reader() -> None:
            try:
                for _ in range(5):
                    code, _, raw = _http_request(
                        "POST",
                        f"{ENV['base_url']}/api/backfill-vcard",
                        body={"targets": [{"chat_jid": self.seed["alice_jid"], "message_id": "msg-vcard"}]},
                        headers={"X-Bridge-Token": ENV["token"]},
                    )
                    self.assertEqual(code, 200, raw)
            except Exception as exc:
                errors.append(exc)

        threads = [
            threading.Thread(target=writer, args=(0,)),
            threading.Thread(target=writer, args=(1,)),
            threading.Thread(target=mcp_reader),
            threading.Thread(target=http_reader),
        ]
        for t in threads:
            t.start()
        for t in threads:
            t.join(timeout=15.0)
            self.assertFalse(t.is_alive(), "concurrent WAL worker timed out")
        self.assertEqual(errors, [], f"WAL concurrency errors: {errors}")

        # Deterministic busy-lock contention: second writer succeeds once lock releases.
        lock_acquired = threading.Event()
        writer_started = threading.Event()
        busy_errors: list[Exception] = []

        def holder() -> None:
            c = sqlite3.connect(ENV["db_path"], isolation_level=None, timeout=15.0)
            try:
                c.execute("BEGIN IMMEDIATE")
                lock_acquired.set()
                writer_started.wait(timeout=5.0)
                time.sleep(0.15)
                c.execute("COMMIT")
            except Exception as exc:
                busy_errors.append(exc)
            finally:
                c.close()

        def contended_writer() -> None:
            lock_acquired.wait(timeout=5.0)
            writer_started.set()
            c = sqlite3.connect(ENV["db_path"], timeout=15.0)
            try:
                c.execute("PRAGMA busy_timeout=15000")
                c.execute(
                    "INSERT OR REPLACE INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES (?, ?, ?, ?, ?, 0)",
                    ("wal-contended", self.seed["bob_jid"], "15550100202", "contended-ok", now_str),
                )
                c.commit()
            except Exception as exc:
                busy_errors.append(exc)
            finally:
                c.close()

        th, tw = threading.Thread(target=holder), threading.Thread(target=contended_writer)
        th.start()
        tw.start()
        th.join(timeout=10.0)
        tw.join(timeout=10.0)
        self.assertEqual(busy_errors, [], f"busy retry contention errors: {busy_errors}")

    def test_04_storage_and_read_paths_bridge_and_mcp(self) -> None:
        # Bridge /api/backfill-vcard reads stored vCard from messages.db.
        code, _, raw = _http_request(
            "POST",
            f"{ENV['base_url']}/api/backfill-vcard",
            body={"targets": [{"chat_jid": self.seed["alice_jid"], "message_id": "msg-vcard"}]},
            headers={"X-Bridge-Token": ENV["token"]},
        )
        self.assertEqual(code, 200, raw)
        vcard_resp = json.loads(raw)
        self.assertTrue(vcard_resp["ok"])
        item = vcard_resp["results"][0]
        self.assertEqual(item["status"], "already_stored")
        self.assertTrue(item["stored"])
        self.assertEqual(item["media_type"], "vcard")
        self.assertEqual(item["method"], "existing")
        self.assertIn("[Contact] Alice Example", item["content"])

        # Bridge /api/download serves cached local media file from scratch store.
        code, _, raw = _http_request(
            "POST",
            f"{ENV['base_url']}/api/download",
            body={"message_id": "msg-media", "chat_jid": self.seed["alice_jid"]},
            headers={"X-Bridge-Token": ENV["token"]},
        )
        self.assertEqual(code, 200, raw)
        dl_resp = json.loads(raw)
        self.assertTrue(dl_resp["success"])
        self.assertEqual(dl_resp["filename"], "cached_note.txt")
        self.assertEqual(os.path.realpath(dl_resp["path"]), self.seed["cached_file"])

        # Python MCP read paths over chats, messages, contacts, and vCards.
        chats = WA_MOD.list_chats(limit=20)
        chat_jids = {c.jid for c in chats}
        self.assertIn(self.seed["alice_jid"], chat_jids)
        self.assertIn(self.seed["group_jid"], chat_jids)

        alice_chat = WA_MOD.get_chat(self.seed["alice_jid"])
        self.assertIsNotNone(alice_chat)
        self.assertEqual(alice_chat.name, "Alice Synthetic")

        msg_text = WA_MOD.list_messages(query="[Contact] Alice Example", include_context=False)
        self.assertIn("alice@example.com", msg_text)

        ctx = WA_MOD.get_message_context("msg-a2", before=1, after=1)
        self.assertEqual(ctx.message.id, "msg-a2")
        self.assertEqual(len(ctx.before), 1)
        self.assertGreaterEqual(len(ctx.after), 1)

        last_inter = WA_MOD.get_last_interaction(self.seed["alice_jid"])
        self.assertIn("Follow up question from Alice", last_inter)

        contacts = WA_MOD.search_contacts("Synthetic")
        contact_jids = {c.jid for c in contacts}
        self.assertIn(self.seed["alice_jid"], contact_jids)
        self.assertNotIn(self.seed["group_jid"], contact_jids)

        direct = WA_MOD.get_direct_chat_by_contact("15550100101")
        self.assertIsNotNone(direct)
        self.assertEqual(direct.jid, self.seed["alice_jid"])

        contact_chats = WA_MOD.get_contact_chats(self.seed["alice_jid"])
        self.assertTrue(any(c.jid == self.seed["alice_jid"] for c in contact_chats))

        ctx_chats = WA_MOD.get_chats_with_context(only_incoming=True, context_messages=3)
        ctx_jids = {c["jid"] for c in ctx_chats}
        self.assertIn(self.seed["alice_jid"], ctx_jids)
        self.assertIn(self.seed["group_jid"], ctx_jids)

    def test_05_locked_chat_exclusion(self) -> None:
        locked_jid = self.seed["locked_jid"]
        sentinel = self.seed["locked_sentinel"]

        # Bridge /api/backfill-vcard refuses locked chats.
        code, _, raw = _http_request(
            "POST",
            f"{ENV['base_url']}/api/backfill-vcard",
            body={"targets": [{"chat_jid": locked_jid, "message_id": "msg-lock1"}]},
            headers={"X-Bridge-Token": ENV["token"]},
        )
        self.assertEqual(code, 200, raw)
        item = json.loads(raw)["results"][0]
        self.assertEqual(item["status"], "refused_locked")
        self.assertFalse(item["stored"])
        self.assertEqual(item["error"], "chat is locked")

        # Broad Python MCP read paths exclude locked chats while keeping unlocked chats.
        listed_jids = {c.jid for c in WA_MOD.list_chats(limit=50)}
        self.assertIn(self.seed["alice_jid"], listed_jids)
        self.assertNotIn(locked_jid, listed_jids)

        broad_msgs = WA_MOD.list_messages(query=sentinel, include_context=False)
        self.assertNotIn(sentinel, broad_msgs)

        searched = WA_MOD.search_contacts("Locked Vault")
        self.assertEqual(searched, [])

        contact_chats = WA_MOD.get_contact_chats(locked_jid)
        self.assertEqual(contact_chats, [])

        ctx_jids = {c["jid"] for c in WA_MOD.get_chats_with_context(limit=50)}
        self.assertIn(self.seed["alice_jid"], ctx_jids)
        self.assertNotIn(locked_jid, ctx_jids)

        # Explicit single-chat lookup in list_messages currently returns the chat per whatsapp.py.
        explicit = WA_MOD.list_messages(chat_jid=locked_jid, include_context=False)
        self.assertIn(sentinel, explicit)


class JUnitTestResult(unittest.TextTestResult):
    def __init__(self, stream, descriptions, verbosity):
        super().__init__(stream, descriptions, verbosity)
        self.records: list[dict] = []
        self._starts: dict[str, float] = {}

    def startTest(self, test):
        super().startTest(test)
        self._starts[test.id()] = time.monotonic()

    def _rec(self, test, status: str, detail: str = "") -> None:
        elapsed = time.monotonic() - self._starts.get(test.id(), time.monotonic())
        self.records.append({"id": test.id(), "status": status, "time": elapsed, "detail": detail})

    def addSuccess(self, test):
        super().addSuccess(test)
        self._rec(test, "pass")

    def addFailure(self, test, err):
        super().addFailure(test, err)
        self._rec(test, "failure", self._exc_info_to_string(err, test))

    def addError(self, test, err):
        super().addError(test, err)
        self._rec(test, "error", self._exc_info_to_string(err, test))

    def addSkip(self, test, reason):
        super().addSkip(test, reason)
        self._rec(test, "skipped", reason)


def _write_junit(path: pathlib.Path, suite_name: str, records: list[dict]) -> None:
    failures = sum(1 for r in records if r["status"] == "failure")
    errors = sum(1 for r in records if r["status"] == "error")
    skipped = sum(1 for r in records if r["status"] == "skipped")
    total_time = sum(r["time"] for r in records)
    suite = ET.Element(
        "testsuite",
        name=suite_name,
        tests=str(len(records)),
        failures=str(failures),
        errors=str(errors),
        skipped=str(skipped),
        time=f"{total_time:.3f}",
    )
    for rec in records:
        tc = ET.SubElement(suite, "testcase", classname=suite_name, name=rec["id"], time=f"{rec['time']:.3f}")
        if rec["status"] in ("failure", "error"):
            ET.SubElement(tc, rec["status"]).text = rec["detail"]
        elif rec["status"] == "skipped":
            ET.SubElement(tc, "skipped", message=rec["detail"])
    ET.ElementTree(suite).write(path, encoding="utf-8", xml_declaration=True)


def _convert_go_json_to_junit(json_path: str, txt_out: str, xml_out: str) -> int:
    records: list[dict] = []
    outputs: dict[str, list[str]] = {}
    all_lines: list[str] = []
    for raw in pathlib.Path(json_path).read_text(encoding="utf-8").splitlines():
        if not raw.strip():
            continue
        ev = json.loads(raw)
        test = ev.get("Test")
        action = ev.get("Action")
        if "Output" in ev:
            all_lines.append(ev["Output"])
            if test:
                outputs.setdefault(test, []).append(ev["Output"])
        if test and action in ("pass", "fail", "skip"):
            status = {"pass": "pass", "fail": "failure", "skip": "skipped"}[action]
            records.append(
                {
                    "id": test,
                    "status": status,
                    "time": float(ev.get("Elapsed", 0.0)),
                    "detail": "".join(outputs.get(test, [])),
                }
            )
    pathlib.Path(txt_out).write_text("".join(all_lines), encoding="utf-8")
    _write_junit(pathlib.Path(xml_out), "whatsapp-bridge-go-wal", records)
    passed = sum(1 for r in records if r["status"] == "pass")
    failed = sum(1 for r in records if r["status"] != "pass")
    if passed == 0 or failed > 0:
        print(f"FAIL-CLOSED Go WAL suite: passed={passed} non_pass={failed}", file=sys.stderr)
        return 1
    return 0


def main() -> int:
    if len(sys.argv) == 5 and sys.argv[1] == "--go-json-to-junit":
        return _convert_go_json_to_junit(sys.argv[2], sys.argv[3], sys.argv[4])

    global ENV, WA_MOD
    ENV = _assert_isolation()
    _install_requests_shim_if_missing()
    sys.path.insert(0, os.path.join(ENV["repo_root"], "whatsapp-mcp-server"))
    import whatsapp as wa_mod

    if os.path.realpath(wa_mod.MESSAGES_DB_PATH) != ENV["db_path"]:
        raise RuntimeError(f"whatsapp.MESSAGES_DB_PATH mismatch: {wa_mod.MESSAGES_DB_PATH}")
    WA_MOD = wa_mod

    suite = unittest.defaultTestLoader.loadTestsFromTestCase(BridgeVerificationTests)
    buf = io.StringIO()
    runner = unittest.TextTestRunner(stream=buf, verbosity=2, resultclass=JUnitTestResult)
    result: JUnitTestResult = runner.run(suite)  # type: ignore[assignment]
    report_text = buf.getvalue()
    print(report_text, end="")

    evidence = pathlib.Path(ENV["evidence"])
    (evidence / "e2e-unittest.txt").write_text(report_text, encoding="utf-8")
    _write_junit(evidence / "e2e-junit.xml", "whatsapp-bridge-e2e", result.records)

    # Fail closed: require testsRun > 0, 0 failures, 0 errors, 0 skipped.
    if result.testsRun == 0 or result.failures or result.errors or result.skipped:
        print(
            f"FAIL-CLOSED E2E suite: run={result.testsRun} failures={len(result.failures)} "
            f"errors={len(result.errors)} skipped={len(result.skipped)}",
            file=sys.stderr,
        )
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
