#!/usr/bin/env python3
"""Records testdata/corpus/scenario by driving a live Demo through its API.

Spends Copilot credits. Needs the pinned CodeQL CLI, the Copilot CLI, ql-mcp and gh.

  scripts/record-demo-scenario.py              # record, export, replay
  scripts/record-demo-scenario.py --rehearse   # no sessions; export and replay under /tmp only
  scripts/record-demo-scenario.py --retest     # re-test under the pinned CodeQL and append (no Copilot)
  scripts/record-demo-scenario.py --extend     # record more sessions and append

Runs under /tmp/abom-scenario so recorded test databases name no home directory.
"""

import argparse
import json
import os
import re
import shutil
import signal
import subprocess
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
CORPUS = ROOT / "testdata" / "corpus"
SCENARIO = CORPUS / "scenario"
WORK = Path("/tmp/abom-scenario")
MARKER = WORK / ".abom-scenario"
ADDR = "127.0.0.1:8097"
EGRESS = "127.0.0.1:8096"
CONTROL = {"X-Abom-Control": "1", "Content-Type": "application/json", "Sec-Fetch-Site": "same-origin"}
ANALYST, OPERATOR = "avery-analyst", "omar-operator"
# The longest a session may run, as the harness bounds it, with a margin for its last events.
SESSION_TIMEOUT = 50 * 60
RUN_TIMEOUT = 90 * 60
ENDED = {"finished", "stopped", "failed", "interrupted"}


def say(*parts):
    print(time.strftime("%H:%M:%S"), *parts, flush=True)


def die(message):
    say("FAILED:", message)
    sys.exit(1)


def run(*args, **kwargs):
    say("$", " ".join(str(a) for a in args))
    done = subprocess.run([str(a) for a in args], capture_output=True, text=True, check=False, **kwargs)
    if done.returncode != 0:
        die(f"{args[0]} failed:\n{done.stdout}\n{done.stderr}")
    return done.stdout


def pin():
    return (ROOT / ".codeql-version").read_text().strip().removeprefix("v")


def codeql_cli():
    """The CodeQL executable itself, not a gh codeql shim, which gives gh no credential."""
    out = json.loads(run(tool("codeql"), "version", "--format=json"))
    cli = Path(out["unpackedLocation"]) / "codeql"
    if out["version"] != pin():
        die(f"CodeQL {out['version']} is installed, and the scenario is recorded under {pin()}")
    return cli


def tool(name):
    # By name on PATH only, so no environment variable names what runs; choose one by putting it first on PATH.
    found = shutil.which(name)
    if not found:
        die(f"{name} is not on PATH")
    return Path(found)


def checked_qlmcp(qlmcp):
    """ql-mcp, from the CodeQL release the scenario pins or a later patch of it: another release's PrintAST
    names a predicate its own pack lacks, so every session would fail without printing a tree."""
    # It names its release only in the first line it logs, and stops there when it finds no CodeQL.
    done = subprocess.run([str(qlmcp)], capture_output=True, text=True, check=False, stdin=subprocess.DEVNULL,
                          env=dict(os.environ, CODEQL_PATH="/nonexistent/codeql"), timeout=60)
    found = re.search(r"McpServer v(\d+)\.(\d+)\.(\d+)", done.stdout + done.stderr)
    if not found:
        die(f"{qlmcp} names no release, and a recording needs ql-mcp {pin()}")
    want = pin().split(".")
    if list(found.groups()[:2]) != want[:2] or int(found.group(3)) < int(want[2]):
        die(f"{qlmcp} is ql-mcp {'.'.join(found.groups())}, and a recording needs {pin()}: "
            f"put codeql-development-mcp-server@{pin()} first on PATH")
    return qlmcp


def api(method, path, persona=None, body=None, ok=(200,)):
    headers = dict(CONTROL) if method != "GET" else {}
    if persona:
        headers["X-Abom-Demo-Persona"] = persona
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(f"http://{ADDR}{path}", data=data, method=method, headers=headers)
    try:
        with urllib.request.urlopen(req, timeout=600) as resp:
            status, text = resp.status, resp.read().decode()
    except urllib.error.HTTPError as err:
        status, text = err.code, err.read().decode()
    if status not in ok:
        die(f"{method} {path} as {persona} answered {status}: {text[:2000]}")
    return status, (json.loads(text) if text.strip().startswith(("{", "[")) else text)


def wait_until(what, done, timeout, every):
    end = time.time() + timeout
    while time.time() < end:
        value = done()
        if value:
            return value
        time.sleep(every)
    die(f"waited {timeout // 60} minutes for {what}")


class Demo:
    """A Demo served from a fresh workspace, with its egress proxy and, when recording, Copilot.
    One built from the history as recorded is where what it records is appended."""

    def __init__(self, sessions, from_history):
        self.rehearse, self.from_history = not sessions, from_history
        self.dir = WORK / "demo"
        self.recording = WORK / "recording"
        self.sources = WORK / "sources"
        self.processes = []

    def prepare(self, binary):
        if WORK.exists():
            if not MARKER.exists():
                die(f"{WORK} exists and this script did not make it; remove it yourself")
            shutil.rmtree(WORK)
        WORK.mkdir(parents=True)
        MARKER.write_text("made by scripts/record-demo-scenario.py; it removes this directory\n")
        authored = json.loads((SCENARIO / "scenario.json").read_text())
        if not authored.get("personas"):
            die(f"{SCENARIO / 'scenario.json'} names nobody to record as")
        if self.from_history:
            # The history as recorded: what is appended begins from exactly the instance it replays into.
            shutil.copytree(CORPUS, self.sources)
        else:
            # Start from the corpus with an empty history, as a replay does.
            shutil.copytree(CORPUS, self.sources, ignore=shutil.ignore_patterns("scenario"))
            (self.sources / "scenario").mkdir()
            (self.sources / "scenario" / "scenario.json").write_text(json.dumps(
                {"format": authored["format"], "codeql": authored["codeql"], "personas": authored["personas"],
                 "controls": []}, indent=2) + "\n")
        run(binary, "demo", "init", "--dir", self.dir, "--sources", self.sources)

    def install(self, cli, qlmcp):
        paths = [cli.parent] + ([qlmcp.parent] if qlmcp else [])
        env = dict(os.environ, PATH=os.pathsep.join([*map(str, paths), os.environ["PATH"]]))
        for manifest in sorted((ROOT / "ql").rglob("codeql-pack.yml")):
            if ".codeql" not in manifest.parts:
                run(cli, "pack", "install", manifest.parent)
        if qlmcp:
            setup = qlmcp.parent / "codeql-development-mcp-server-setup-packs"
            if setup.exists():
                run(setup, "--language", "actions", env=env)
            run(cli, "pack", "download", f"advanced-security/ql-mcp-actions-tools-src@{pin()}")
        run(cli, "pack", "install", self.dir / "ql")
        run(cli, "pack", "install", "--additional-packs", self.dir / "ql", self.dir / "ql" / "test")

    def start(self, binary, cli, copilot, qlmcp):
        # Nothing past this has a finally yet, and the proxy and server hold fixed ports.
        try:
            self.serve(binary, cli, copilot, qlmcp)
        except BaseException:
            self.stop()
            raise

    def serve(self, binary, cli, copilot, qlmcp):
        args = [binary, "demo", "serve", "--dir", self.dir, "--addr", ADDR, "--codeql", cli,
                "--record", self.recording, "--scenario", self.sources / "scenario"]
        if not self.rehearse:
            token = subprocess.run(["gh", "auth", "token"], capture_output=True, text=True,
                                   check=False).stdout.strip()
            if not token:
                die("gh is not signed in, so Copilot has no credential")
            secret = self.dir / "secrets" / "copilot-token"
            secret.write_text(token + "\n")
            secret.chmod(0o600)
            ca = self.dir / "egress-ca.pem"
            self.spawn([binary, "demo", "egress", "--addr", EGRESS, "--ca-out", ca], "egress.log")
            wait_until("the egress proxy", lambda: ca.exists() and ca.stat().st_size > 0, 30, 0.5)
            args += ["--copilot-cli", copilot, "--ql-mcp", qlmcp, "--egress-proxy", f"http://{EGRESS}",
                     "--egress-ca", ca, "--authoring-credits", "0"]
        self.spawn(args, "serve.log")

        def answering():
            try:
                return api("GET", "/api/instance")[1]
            except (urllib.error.URLError, ConnectionError):
                return None
        instance = wait_until("the Demo to answer", answering, 120, 1)
        if not self.rehearse and instance.get("authoring") != "copilot":
            die(f"authoring is unavailable: {instance.get('authoringReason')}")
        say("the Demo answers on", ADDR, "recording into", self.recording)

    def spawn(self, args, log):
        handle = open(WORK / log, "w", encoding="utf-8")
        try:
            process = subprocess.Popen([str(a) for a in args], stdout=handle, stderr=subprocess.STDOUT)
        except BaseException:
            handle.close()
            raise
        self.processes.append((process, handle))

    def stop(self):
        # SIGINT first, so the recording writes the sessions it holds.
        for p, handle in reversed(self.processes):
            try:
                p.send_signal(signal.SIGINT)
                try:
                    p.wait(timeout=60)
                except subprocess.TimeoutExpired:
                    p.kill()
                    p.wait()
            finally:
                handle.close()


def example(persona, e):
    """An example as the request form makes one: a link read from the repository, or pasted text."""
    if "url" in e:
        return api("POST", "/api/query-requests/example", persona, {"side": e["side"], "url": e["url"]})[1]
    return {"side": e["side"], "text": e["text"]}


def file_request(spec):
    examples = [example(ANALYST, e) for e in spec["examples"]]

    def side(s):
        return "\n".join(e["text"].rstrip("\n") for e in examples if e["side"] == s)
    body = {k: spec[k] for k in ("title", "slug", "description", "kind", "metadata") if k in spec}
    body.update({"recommendation": spec.get("recommendation", ""), "queryId": spec.get("queryId", ""),
                 "examples": examples, "compliant": side("compliant"), "nonCompliant": side("non-compliant")})
    listed = api("POST", "/api/query-requests", ANALYST, body)[1]["requests"]
    filed = max(listed, key=lambda r: r["rowId"])
    say(f"filed request {filed['rowId']}: {spec['title']}")
    return filed["rowId"]


def request(rid):
    return next(r for r in api("GET", "/api/query-requests")[1]["requests"] if r["rowId"] == rid)


def working(query_id):
    rows = api("GET", "/api/queries")[1]["queries"]
    return next((q for q in rows if q.get("working") and q["queryId"] == query_id), None)


def passing(query_id):
    q = working(query_id) if query_id else None
    return q is not None and all(s["state"] == "passing" for s in q.get("steps", []))


def session(rid):
    """One session on a request, run to its end, and whether its query came out passing."""
    api("POST", f"/api/query-requests/{rid}/sessions", ANALYST, {})
    say(f"session on request {rid} under way")

    def ended():
        listed = api("GET", f"/api/query-requests/{rid}/sessions")[1]
        sessions = listed if isinstance(listed, list) else listed.get("sessions", [])
        return sessions[0] if sessions and sessions[0]["state"] in ENDED else None
    s = wait_until(f"the session on request {rid}", ended, SESSION_TIMEOUT, 20)
    if s["state"] != "finished" and not s.get("modelCalls"):
        # Nothing reached the model, so every later session would end the same way: stop spending.
        die(f"session {s['rowId']} {s['state']} before any model call: {s.get('detail')}")
    target = request(rid)["queryId"]
    steps = (working(target) or {}).get("steps", []) if target else []
    say(f"session {s['rowId']} {s['state']}: {s['events']} events, {s['refused']} refused, "
        f"{s.get('modelCalls')} model calls; {target or 'no target'}:",
        ", ".join(f"{x['step']} {x['state']}" for x in steps))
    return passing(target)


def work_requests(specs):
    """Files each request, then works it with a session, and once more where the first left it unproven."""
    ids = [file_request(spec) for spec in specs]
    for rid in ids:
        if not session(rid):
            say(f"request {rid} is not yet passing; one more session")
            session(rid)
    return ids


def advance(query_id, stage):
    q = working(query_id)
    status, answer = api("POST", "/api/queries/stage", OPERATOR,
                         {"queryId": query_id, "queryVersion": q["queryVersion"], "stage": stage}, ok=(200, 400))
    say(f"{query_id} to {stage}:", "done" if status == 200 else answer)
    return status == 200


def promote(query_ids):
    out = []
    for q in query_ids:
        if q and passing(q) and advance(q, "test") and advance(q, "extended-test"):
            out.append(q)
    return out


def start_run(query_ids, held, scope="scope=owned"):
    queries = [{"queryId": q, "queryVersion": working(q)["queryVersion"]} for q in query_ids]
    run_id = api("POST", f"/api/runs?{scope}", ANALYST, {"queries": queries, "held": held})[1]["rowId"]
    api("POST", f"/api/runs/{run_id}/start", ANALYST, {})
    say(f"run {run_id} of {', '.join(query_ids)} under way{' (held)' if held else ''}")

    def done():
        r = api("GET", f"/api/runs/{run_id}")[1]
        return r if r["state"] not in ("pending", "running") else None
    r = wait_until(f"run {run_id}", done, RUN_TIMEOUT, 15)
    say(f"run {run_id} {r['state']}")
    return r


def results_by_query(r):
    counts = {}
    for m in r.get("members", []):
        for q, n in (m.get("byQuery") or {}).items():
            counts[q] = counts.get(q, 0) + n
    return counts


def convert_some(r, query_id, keep=3):
    """Converts a few of a held run's results, as somebody reading them would."""
    for m in r.get("members", []):
        if not (m.get("byQuery") or {}).get(query_id):
            continue
        listed = api("GET", f"/api/runs/{r['rowId']}/results?repository={m['repository']}&query={query_id}")[1]
        picked = [x["heldResultId"] for x in listed["findings"] if x["heldResultId"] and not x["convertedBy"]][:keep]
        if picked:
            api("POST", f"/api/runs/{r['rowId']}/convert", ANALYST,
                {"repository": m["repository"], "results": picked})
            say(f"converted {len(picked)} of {query_id}'s results in {m['repository']}")
            return


def record(plan):
    develop(plan)
    improve(plan)


def develop(plan):
    """The queries requested, developed by sessions, promoted as far as they earn, and run."""
    ids = work_requests(plan["requests"])
    targets = [request(rid)["queryId"] for rid in ids]
    promoted = promote(targets)
    noisy = request(ids[-1])["queryId"]
    findings = [q for q in promoted if q != noisy]
    if findings:
        counted = results_by_query(start_run(findings, held=False))
        for q in findings:
            n = counted.get(q, 0)
            if 1 <= n <= 50 and not working(q).get("reviewRefusal"):
                if advance(q, "review"):
                    advance(q, "deploy")
            elif working(q).get("reviewRefusal"):
                say(f"{q} stays at extended-test: {working(q)['reviewRefusal']}")
    if noisy in promoted:
        start_run([noisy], held=True)


def improve(plan):
    """Requests to improve queries in use, worked by sessions, promoted, and run held to convert."""
    improved = work_requests(plan["improvements"])
    again = promote([request(rid)["queryId"] for rid in improved])
    if again:
        r = start_run(again, held=True)
        for q in again:
            convert_some(r, q)
    for view in plan.get("views", []):
        api("PUT", f"/api/views/{view['name']}", ANALYST, {"predicate": view["predicate"]})


def rehearse(plan):
    """Every control the recording makes that needs no session: a session writes every query a run
    can take, so runs, promotion and conversion are covered by the scenario package's tests."""
    rid = file_request(plan["requests"][0])
    for view in plan.get("views", []):
        api("PUT", f"/api/views/{view['name']}", ANALYST, {"predicate": view["predicate"]})
    say("rehearsed request", rid)


def retest(_plan):
    """Re-runs every working query's tests as Avery under the pinned CodeQL."""
    for q in api("GET", "/api/queries")[1]["queries"]:
        if not q.get("working"):
            continue
        api("POST", "/api/queries/test", ANALYST, {"queryId": q["queryId"], "queryVersion": q["queryVersion"]})
        tested = working(q["queryId"])
        say(f"{q['queryId']} re-tested under CodeQL {pin()}:",
            ", ".join(f"{x['step']} {x['state']}" for x in tested.get("steps", [])))


def main():
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n", maxsplit=1)[0])
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--rehearse", action="store_true",
                      help="every control that needs no session, exported and replayed beside the corpus")
    mode.add_argument("--retest", action="store_true",
                      help="re-test the recorded history under the pinned CodeQL, and append it")
    mode.add_argument("--extend", action="store_true",
                      help="record the improvements over a Demo built from the history, and append them")
    args = parser.parse_args()
    binary = WORK.parent / "abom-scenario-bin" / "codeql-abom"
    binary.parent.mkdir(exist_ok=True)
    run("go", "build", "-o", binary, "./cmd/codeql-abom", cwd=ROOT)
    cli = codeql_cli()
    sessions = not args.rehearse and not args.retest
    from_history = args.retest or args.extend
    copilot = qlmcp = None
    if sessions:
        copilot = tool("copilot")
        qlmcp = checked_qlmcp(tool("codeql-development-mcp-server"))
    plan = json.loads((SCENARIO / "requests.json").read_text())

    demo = Demo(sessions, from_history)
    demo.prepare(binary)
    demo.install(cli, qlmcp)
    demo.start(binary, cli, copilot, qlmcp)
    try:
        phase = retest if args.retest else improve if args.extend else rehearse if args.rehearse else record
        phase(plan)
    finally:
        demo.stop()
    # A rehearsal is exported beside the sources it began from, never into the corpus.
    sources = WORK / "rehearsed-sources" if args.rehearse else CORPUS
    if args.rehearse:
        shutil.copytree(demo.sources, sources)
    appended = ["--append", pin()] if from_history else []
    run(binary, "demo", "export", "--recording", demo.recording, "--out", sources / "scenario", *appended, cwd=ROOT)
    replayed = WORK / "replayed"
    run(binary, "demo", "init", "--dir", replayed, "--sources", sources, cwd=ROOT)
    run(binary, "demo", "check", "--dir", replayed, cwd=ROOT)
    say("recorded, exported into", sources / "scenario", "replayed into", replayed, "and checked")


if __name__ == "__main__":
    main()
