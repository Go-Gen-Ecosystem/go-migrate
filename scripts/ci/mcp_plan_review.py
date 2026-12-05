"""Exercise go-migrate's MCP operator grant against two isolated SQLite files."""
import argparse
from contextlib import closing, contextmanager
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
from threading import Timer


CASES = ("changed", "control")
FIRST = "CREATE TABLE users (id INTEGER PRIMARY KEY)"
SECOND = "CREATE TABLE later (id INTEGER PRIMARY KEY)"


def migration(root, version, name, statement):
    (root / f"{version}_{name}.sql").write_text(
        f"-- +migrate Up\n{statement};\n\n-- +migrate Down\nDROP TABLE {name};\n",
        encoding="utf-8",
    )


def check(condition, reason):
    if not condition:
        raise RuntimeError(reason)


class Session:
    def __init__(self, process):
        self.process = process
        self.request_id = 0

    def send(self, message):
        self.process.stdin.write(json.dumps({"jsonrpc": "2.0", **message}) + "\n")
        self.process.stdin.flush()

    def request(self, method, params):
        self.request_id += 1
        self.send({"id": self.request_id, "method": method, "params": params})
        for line in self.process.stdout:
            reply = json.loads(line)
            if "id" not in reply:
                continue
            check(reply["id"] == self.request_id and "result" in reply, str(reply))
            return reply["result"]
        raise RuntimeError(f"MCP closed stdout during {method}")

    def call(self, name, args):
        result = self.request("tools/call", {"name": name, "arguments": args})
        envelope = result["structuredContent"]
        check(bool(result.get("isError")) == (not envelope["ok"]), str(result))
        return envelope


@contextmanager
def server(binary, directory, grant=None):
    args = [str(binary), "--driver", "sqlite", "--dsn", str(directory / "lab.db"),
            "--dir", str(directory / "migrations"), "mcp"]
    if grant:
        args.extend(["--approve-apply", grant])
    with subprocess.Popen(args, cwd=directory, stdin=subprocess.PIPE,
                          stdout=subprocess.PIPE, text=True, encoding="utf-8") as p:
        print(f"MCP server pid={p.pid} start={datetime.now(timezone.utc).isoformat()} target={directory}", flush=True)
        deadline = Timer(45, p.kill)
        deadline.start()
        try:
            session = Session(p)
            response = session.request("initialize", {
                "protocolVersion": "2025-06-18", "capabilities": {},
                "clientInfo": {"name": "migration-review-lab", "version": "1"},
            })
            check(response["protocolVersion"] == "2025-06-18", str(response))
            session.send({"method": "notifications/initialized"})
            yield session
        finally:
            try:
                p.stdin.close()
                check(p.wait(timeout=10) == 0, "MCP server did not exit normally")
            finally:
                if p.poll() is None:
                    p.kill()
                    p.wait()
                deadline.cancel()


def observe(directory):
    uri = (directory / "lab.db").as_uri() + "?mode=ro"
    with closing(sqlite3.connect(uri, uri=True)) as db:
        names = {r[0] for r in db.execute("SELECT name FROM sqlite_schema WHERE type='table'")}
        rows = db.execute("SELECT version, success FROM gomigrate_history ORDER BY version").fetchall() if "gomigrate_history" in names else []
        marker, = db.execute("SELECT label FROM fixture_marker").fetchone()
    return {"marker": marker, "tables": sorted(names & {"users", "later"}), "history": rows}


def review_plan(binary, directory):
    with server(binary, directory) as client:
        plan = client.call("plan", {})["data"]
    return plan["plan_id"], [sql for m in plan["migrations"] for sql in m["statements"]]


def summary(text):
    print(text, flush=True)
    if summary_path := os.environ.get("GITHUB_STEP_SUMMARY"):
        with open(summary_path, "a", encoding="utf-8") as out:
            print(text, file=out)


def prepare(binary, root):
    reviewed = {}
    for case in CASES:
        directory = root / case
        catalog = directory / "migrations"
        catalog.mkdir(parents=True, exist_ok=False)
        with closing(sqlite3.connect(directory / "lab.db")) as db:
            db.execute("CREATE TABLE fixture_marker (label TEXT PRIMARY KEY)")
            db.execute("INSERT INTO fixture_marker VALUES (?)", (case,))
            db.commit()
        migration(catalog, 1, "users", FIRST)
        plan_id, sql = review_plan(binary, directory)
        check([s.rstrip(";") for s in sql] == [FIRST], str(sql))
        reviewed[case] = plan_id
        summary(f"### Review {case}\n\nTarget: `{directory / 'lab.db'}`  \nOperation: `apply`  \nPlan ID: `{plan_id}`\n\n```sql\n{sql[0]}\n```")
    check(reviewed["changed"] != reviewed["control"], "Target IDs must differ")
    (root / "review.json").write_text(json.dumps(reviewed), encoding="utf-8")
    summary("One apply attempt per target. In the changed case the fixture will add migration 2 after approval. Only the SQL shown above is authorized.")


def execute(binary, root):
    reviewed = json.loads((root / "review.json").read_text(encoding="utf-8"))
    for case in CASES:
        directory = root / case
        reviewed_id = reviewed[case]
        original_id, _ = review_plan(binary, directory)
        check(original_id == reviewed_id, "Baseline plan differs before the experiment")
        if case == "changed":
            migration(directory / "migrations", 2, "later", SECOND)
        live_id, sql = review_plan(binary, directory)
        expected_sql = [FIRST, SECOND] if case == "changed" else [FIRST]
        check([s.rstrip(";") for s in sql] == expected_sql, str(sql))
        check((live_id != reviewed_id) == (case == "changed"), "Unexpected ID comparison")
        before = observe(directory)
        check(before == {"marker": case, "tables": [], "history": []}, str(before))
        with server(binary, directory, reviewed_id) as client:
            reply = client.call("apply", {"confirm": True, "plan_id": reviewed_id})
        code = "ok" if reply["ok"] else reply["error"]["code"]
        after = observe(directory)
        summary(f"### Result for {case}\n\nReviewed: `{reviewed_id}`  \nLive: `{live_id}`  \nMCP apply: `{code}`\n\n```json\n{json.dumps({'sql': sql, 'before': before, 'after': after}, indent=2)}\n```")
        if case == "changed":
            check(code == "plan_changed" and after == before, f"Unexpected drift result: {code} {after}")
        else:
            check(code == "ok" and after == {"marker": case, "tables": ["users"], "history": [("1", 1)]},
                  f"Unexpected control result: {code} {after}")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("phase", choices=("prepare", "execute"))
    parser.add_argument("binary", type=Path)
    parser.add_argument("root", type=Path)
    options = parser.parse_args()
    {"prepare": prepare, "execute": execute}[options.phase](options.binary.resolve(strict=True), options.root.resolve())
