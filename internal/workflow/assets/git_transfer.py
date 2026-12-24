"""Run one Git transfer and classify its own diagnostics for before_run."""

import os
import re
import signal
import subprocess
import sys
import tempfile
import time


def http_error(status):
    if status in ("401", "403"):
        return 12
    if status in ("502", "503", "504"):
        return 17
    return 1


def interrupted(reason):
    return reason in (
        "Empty reply from server",
        "Connection reset by peer",
        "Recv failure: Connection reset by peer",
        "Send failure: Connection reset by peer",
        "GnuTLS recv error (-110): The TLS connection was non-properly terminated.",
    ) or bool(
        re.fullmatch(r"(?:OpenSSL|LibreSSL) SSL_(?:read|write): Connection reset by peer(?:, errno [0-9]+)?", reason)
        or re.match(r"HTTP/2 stream [0-9]+ (?:was not closed cleanly|reset by peer)\b", reason)
    )


def diagnostic(line, ref, statuses):
    if ref and line == f"fatal: couldn't find remote ref {ref}":
        return 13
    if line.startswith("fatal: Authentication failed for '"):
        return 12
    if re.fullmatch(r"fatal: could not read (?:Username|Password) for '.*': terminal prompts disabled", line):
        return 12
    # Match the transport diagnostic, never a URL, ref or remote: message.
    match = re.fullmatch(r"fatal: unable to access '.*': (.+)", line)
    if match:
        return transport_error(match[1], statuses) or 1

    rpc = re.fullmatch(r"error: RPC failed; (?:HTTP (\d+) )?curl (\d+)(?: (.*))?", line)
    if not rpc:
        return None
    status, curl, message = rpc.groups()
    if status and status not in ("000", "200"):
        statuses.add(status)
    detail = transport_error(message or "", statuses)
    if curl == "22":
        if not status and not (message or "").startswith("The requested URL returned error: "):
            return 1
        code = http_error(status) if status else detail
    elif curl in ("55", "56", "92"):
        code = 16 if detail == 16 else 1
    else:
        code = {"6": 10, "7": 11, "18": 16, "28": 15, "52": 16, "60": 18}.get(curl, 1)
    if status and status not in ("000", "200") and http_error(status) != code:
        return 1
    # A generic failure to connect gives no cause. An explicit refusal
    # contradicts curl 28, just as an operation timeout contradicts curl 7.
    if curl == "28" and detail == 11 and message.partition(": ")[2] in ("", "Couldn't connect to server"):
        return 15
    if curl == "7" and detail == 15 and message.startswith("Failed to connect to "):
        return 15
    if detail and detail != code:
        return 1
    return code or 1


def transport_error(reason, statuses):
    status = re.fullmatch(r"The requested URL returned error: (\d+)", reason)
    if status:
        statuses.add(status[1])
        return http_error(status[1])
    if reason.startswith("Could not resolve host:"):
        return 10
    if reason.startswith((
        "Connection timed out", "Operation timed out", "Operation too slow.",
        "Timeout was reached", "SSL connection timeout",
    )):
        return 15
    if reason.startswith("Failed to connect to "):
        return 15 if reason.lower().endswith(("timed out", "timeout was reached")) else 11
    if interrupted(reason):
        return 16
    if re.fullmatch(r"end of response with [0-9]+ bytes? missing", reason):
        return 16
    if re.fullmatch(r"transfer closed with (?:[0-9]+ bytes? remaining to read|outstanding read data remaining)", reason):
        return 16
    if reason.startswith((
        "SSL certificate problem:", "server certificate verification failed",
        "SSL: no alternative certificate subject name matches target hostname",
        "SSL: certificate subject name ",
    )):
        return 18
    return None


def transfer(args, ref, partial):
    reasons = set()
    statuses = set()
    # Helpers may inherit stderr. Read only the bytes present when Git exits,
    # with a separate read offset so a late writer cannot move our cursor.
    with tempfile.NamedTemporaryFile(dir="/tmp", delete=False) as log, open(log.name, "rb") as diagnostics:
        os.unlink(log.name)  # Do not leave a log behind if the hook is killed.
        git = subprocess.run(
            ["git", *args], env=dict(os.environ, LC_ALL="C", GIT_TERMINAL_PROMPT="0"),
            # A diff may contain private source code, including on a failed attempt.
            stdout=subprocess.DEVNULL if partial else sys.stderr, stderr=log,
        )
        remaining = os.fstat(log.fileno()).st_size
        while remaining:
            line = diagnostics.readline(remaining)
            if not line:
                break
            remaining -= len(line)
            if not partial:
                sys.stderr.buffer.write(line)
            elif line.rstrip() == b"warning: filtering not recognized by server, ignoring":
                print("before_run: filter_ignored", file=sys.stderr)
            if git.returncode:
                reason = diagnostic(line.decode("utf-8", "replace").rstrip("\r\n"), ref, statuses)
                if reason is not None:
                    reasons.add(reason)
    if len(statuses) > 1:
        reasons.add(1)
    if git.returncode == 0:
        return 0
    if git.returncode < 0:
        # A failed HTTP helper can close its pipe while Git is still writing.
        if git.returncode == -signal.SIGPIPE and len(reasons) == 1 and 1 not in reasons:
            return reasons.pop()
        return 128 - git.returncode
    return reasons.pop() if len(reasons) == 1 else 1


def main(partial, attempt, args):
    ref = args[-1][1:].split(":", 1)[0] if args[-1].startswith("+refs/") else None
    if not partial:
        return transfer(args, ref, False)

    stage = args[0]
    if stage == "fetch":
        stage = "fetch_mr" if ref else "fetch_origin"
    label = f"before_run: stage={stage} attempt={attempt}"
    print(f"{label} start", file=sys.stderr, flush=True)
    start = time.monotonic_ns()
    code = transfer(args, ref, True)
    elapsed = (time.monotonic_ns() - start) // 1_000_000
    print(f"{label} duration_ms={elapsed} code={code}", file=sys.stderr)
    return code


if __name__ == "__main__":
    sys.exit(main(sys.argv[1] == "true", sys.argv[2], sys.argv[3:]))
