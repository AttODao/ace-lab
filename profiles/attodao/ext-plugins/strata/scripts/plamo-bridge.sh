#!/usr/bin/env bash
set -euo pipefail

exec python3 -c '
import json
import os
import sys
import urllib.error
import urllib.request

OLLAMA_URL = (
    os.environ.get("OLLAMA_URL")
    or os.environ.get("PLAMO_OLLAMA_URL")
    or "http://10.250.0.1:11434/api/generate"
)
MODEL = os.environ.get("PLAMO_MODEL", "plamo-2-translate:latest")
TIMEOUT_S = float(os.environ.get("PLAMO_TIMEOUT_S", "14"))


def main() -> int:
    raw = sys.stdin.read()
    if not raw.strip():
        sys.stderr.write("plamo-bridge: empty stdin payload\n")
        return 1
    try:
        req_obj = json.loads(raw)
    except json.JSONDecodeError as exc:
        sys.stderr.write(f"plamo-bridge: invalid input json: {exc}\n")
        return 1

    stage = str(req_obj.get("stage", "")).strip()
    text = str(req_obj.get("text", ""))
    if not text.strip():
        sys.stdout.write(json.dumps({"text": text}, ensure_ascii=False) + "\n")
        return 0

    if stage == "pre_prompt":
        prompt = (
            "Translate the following user prompt into clear English while preserving "
            "all code blocks, identifiers, file paths, and commands verbatim:\n\n"
            + text
        )
    elif stage == "post_response":
        prompt = (
            "Translate the following assistant response into natural Japanese while preserving "
            "all code blocks, identifiers, file paths, and commands verbatim:\n\n"
            + text
        )
    else:
        sys.stdout.write(json.dumps({"text": text}, ensure_ascii=False) + "\n")
        return 0

    payload = json.dumps(
        {
            "model": MODEL,
            "prompt": prompt,
            "stream": False,
        },
        ensure_ascii=False,
    ).encode("utf-8")

    http_req = urllib.request.Request(
        OLLAMA_URL,
        data=payload,
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    try:
        with urllib.request.urlopen(http_req, timeout=TIMEOUT_S) as resp:
            if resp.status < 200 or resp.status >= 300:
                sys.stderr.write(f"plamo-bridge: ollama HTTP {resp.status}\n")
                return 1
            resp_data = json.loads(resp.read().decode("utf-8"))
    except (urllib.error.URLError, TimeoutError, OSError, json.JSONDecodeError) as exc:
        sys.stderr.write(f"plamo-bridge: ollama request failed: {exc}\n")
        return 1

    translated = resp_data.get("response")
    if not isinstance(translated, str) or not translated.strip():
        sys.stderr.write("plamo-bridge: empty translation response from ollama\n")
        return 1

    sys.stdout.write(json.dumps({"text": translated.strip()}, ensure_ascii=False) + "\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
' "$@"
