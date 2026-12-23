"""Run one Git transfer and classify its own diagnostics for before_run."""

import os
import re
import signal
import subprocess
import sys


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
        re.match(r"HTTP/2 stream [0-9]+ (?:was not closed cleanly|reset by peer)\b", reason)
    )


def diagnostic(line, ref):
    if ref and line == f"fatal: couldn't find remote ref {ref}":
        return 13
    if line.startswith("fatal: Authentication failed for '"):
        return 12
    if re.fullmatch(r"fatal: could not read (?:Username|Password) for '.*': terminal prompts disabled", line):
        return 12
    # Match the transport diagnostic, never a URL, ref or remote: message.
    match = re.fullmatch(r"fatal: unable to access '.*': (.+)", line)
    if match:
        reason = match[1]
        status = re.fullmatch(r"The requested URL returned error: (\d+)", reason)
        if status:
            return http_error(status[1])
        if reason.startswith("Could not resolve host:"):
            return 10
        if reason.startswith(("Connection timed out", "Operation timed out", "Operation too slow.", "Timeout was reached")):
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
        return 1

    rpc = re.fullmatch(r"error: RPC failed; (?:HTTP (\d+) )?curl (\d+)(?: (.*))?", line)
    if rpc:
        if rpc[1] and rpc[1] != "200":
            return http_error(rpc[1])
        if rpc[2] in ("55", "56", "92") and interrupted(rpc[3] or ""):
            return 16
        return {"18": 16, "28": 15, "52": 16, "60": 18}.get(rpc[2], 1)
    return None


def main(args):
    ref = args[-1][1:].split(":", 1)[0] if args[-1].startswith("+refs/") else None
    reasons = set()
    with subprocess.Popen(
        ["git", *args], env=dict(os.environ, LC_ALL="C", GIT_TERMINAL_PROMPT="0"),
        stdout=sys.stderr, stderr=subprocess.PIPE,
    ) as git:
        for line in git.stderr:
            sys.stderr.buffer.write(line)
            reason = diagnostic(line.decode("utf-8", "replace").rstrip("\r\n"), ref)
            if reason is not None:
                reasons.add(reason)
    if git.returncode == 0:
        return 0
    if git.returncode < 0:
        # A failed HTTP helper can close its pipe while Git is still writing.
        if git.returncode == -signal.SIGPIPE and len(reasons) == 1 and 1 not in reasons:
            return reasons.pop()
        return 128 - git.returncode
    return reasons.pop() if len(reasons) == 1 else 1


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
