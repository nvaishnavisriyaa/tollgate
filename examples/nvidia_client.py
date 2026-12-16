"""Call an NVIDIA build API model through Tollgate, with streaming and thinking.

This is NVIDIA's sample request, pointed at the gateway instead of at
integrate.api.nvidia.com. The client sends its *gateway* key; Tollgate
checks it, rate-limits, runs the guardrails, and swaps in the NVIDIA key
(from NVIDIA_API_KEY on the gateway's machine). The NVIDIA key never
needs to be on the client.

    pip install requests
    python examples/nvidia_client.py "Which number is larger, 9.11 or 9.8?"
    python examples/nvidia_client.py --no-stream "hi"

Environment (all optional):
    TOLLGATE_URL   gateway address        (default http://localhost:8080)
    TOLLGATE_KEY   gateway client key     (default demo-key-alice)
    MODEL          NVIDIA model ID        (default nvidia/nemotron-3.5-bolt-e4b)
"""

import argparse
import json
import os
import sys

try:
    import requests
except ImportError:
    sys.exit("This example needs the requests library: pip install requests")


def sse_events(resp):
    """Yield the data of each Server-Sent Event in a streaming response.

    The stream is read as raw bytes and decoded as UTF-8 line by line. Using
    resp.iter_lines(decode_unicode=True) breaks on real model output: the
    stream's Content-Type has no charset, so requests decodes it as
    ISO-8859-1, and str.splitlines() then splits inside JSON at characters
    such as U+0085 and U+2028 (a UTF-8 byte 0x85 appears in "Å", "∅", "≅"...).
    SSE lines end only at \n, \r\n or \r.
    """
    buf = b""
    data = []
    for raw in resp.iter_content(chunk_size=None):
        buf += raw
        # Hold back a trailing \r: it may be the first half of a \r\n split across reads.
        hold = b"\r" if buf.endswith(b"\r") else b""
        text = buf[: len(buf) - len(hold)]
        *lines, rest = text.replace(b"\r\n", b"\n").replace(b"\r", b"\n").split(b"\n")
        buf = rest + hold
        for line in lines:
            if not line:  # a blank line ends the event
                if data:
                    yield "\n".join(data)
                    data = []
            elif line.startswith(b"data:"):
                data.append(line[5:].removeprefix(b" ").decode("utf-8"))
    if data:
        yield "\n".join(data)


def main() -> int:
    # Print model output safely even when stdout is a pipe or a non-UTF-8 console.
    for stream_ in (sys.stdout, sys.stderr):
        stream_.reconfigure(encoding="utf-8", errors="replace")

    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("prompt", nargs="?", default="Which number is larger, 9.11 or 9.8?")
    ap.add_argument("--no-stream", action="store_true", help="wait for the whole reply")
    ap.add_argument("--no-thinking", action="store_true", help="turn the model's reasoning off")
    args = ap.parse_args()

    url = os.environ.get("TOLLGATE_URL", "http://localhost:8080").rstrip("/") + "/v1/chat/completions"
    stream = not args.no_stream
    headers = {
        # NVIDIA's sample writes "Bearer $NVIDIA_API_KEY", but Python does not
        # expand $VARS in strings, so that sends the literal text and gets a 401.
        # Here the key is read properly, and it is the gateway key, not NVIDIA's.
        "Authorization": "Bearer " + os.environ.get("TOLLGATE_KEY", "demo-key-alice"),
        "Accept": "text/event-stream" if stream else "application/json",
    }
    payload = {
        "model": os.environ.get("MODEL", "nvidia/nemotron-3.5-bolt-e4b"),
        "messages": [{"role": "user", "content": args.prompt}],
        "temperature": 1,
        "top_p": 0.95,
        "max_tokens": 1024,
        "seed": 42,
        "stream": stream,
        "chat_template_kwargs": {"enable_thinking": not args.no_thinking},
    }
    if stream:
        # Ends the stream with a usage chunk, so the gateway can count tokens.
        payload["stream_options"] = {"include_usage": True}

    try:
        resp = requests.post(url, headers=headers, json=payload, stream=stream, timeout=(5, 300))
    except requests.ConnectionError:
        print(f"Could not reach the gateway at {url}. Is it running?", file=sys.stderr)
        return 1
    except requests.Timeout:
        print("The gateway did not answer in time.", file=sys.stderr)
        return 1

    with resp:
        print(f"[backend: {resp.headers.get('X-Tollgate-Backend', 'none')}, "
              f"request id: {resp.headers.get('X-Request-Id', '?')}]", file=sys.stderr)
        if resp.status_code != 200:
            # Gateway errors (401 bad key, 429 rate limited, 400 guardrails) and
            # provider errors (e.g. 401 when NVIDIA_API_KEY is unset) land here.
            print(f"HTTP {resp.status_code}: {resp.text[:2000]}", file=sys.stderr)
            if resp.status_code == 429 and resp.headers.get("Retry-After"):
                print(f"Retry after {resp.headers['Retry-After']}s.", file=sys.stderr)
            return 1
        try:
            return print_json(resp) if not stream else print_stream(resp)
        except (requests.ConnectionError, requests.Timeout, requests.exceptions.ChunkedEncodingError) as e:
            print(f"\nThe connection broke before the reply finished: {e}", file=sys.stderr)
            return 1


def as_dict(v):
    """Return v if it is a JSON object, else an empty dict (providers vary)."""
    return v if isinstance(v, dict) else {}


def text_of(v):
    """Return v if it is a non-empty string, else "" (content can be null)."""
    return v if isinstance(v, str) else ""


def print_json(resp) -> int:
    try:
        body = resp.json()
    except ValueError:
        print(f"The reply was not JSON: {resp.text[:500]}", file=sys.stderr)
        return 1
    choices = as_dict(body).get("choices")
    if not isinstance(choices, list) or not choices:
        print(f"The reply had no choices: {json.dumps(body)[:500]}", file=sys.stderr)
        return 1
    msg = as_dict(as_dict(choices[0]).get("message"))
    thinking = text_of(msg.get("reasoning_content")) or text_of(msg.get("reasoning"))
    if thinking:
        print("--- thinking ---\n" + thinking + "\n--- answer ---")
    print(text_of(msg.get("content")))
    return 0


def print_stream(resp) -> int:
    # Server-Sent Events: one "data: {json}" line per chunk, ending with "data: [DONE]".
    section, done, bad = None, False, 0
    for data in sse_events(resp):
        if data.strip() == "[DONE]":
            done = True
            break
        try:
            chunk = as_dict(json.loads(data))
        except ValueError:
            bad += 1  # skip a garbled chunk rather than lose the whole reply
            continue
        if "error" in chunk:  # some providers report failures inside the stream
            print(f"\nThe provider reported an error: {json.dumps(chunk['error'])[:500]}", file=sys.stderr)
            return 1
        choices = chunk.get("choices")
        for choice in choices if isinstance(choices, list) else []:
            delta = as_dict(as_dict(choice).get("delta"))
            for keys, label in ((("reasoning_content", "reasoning"), "thinking"), (("content",), "answer")):
                text = "".join(text_of(delta.get(k)) for k in keys)
                if text:
                    if section != label:
                        print(f"\n--- {label} ---", flush=True)
                        section = label
                    print(text, end="", flush=True)
    print()
    if bad:
        print(f"(skipped {bad} chunk(s) that were not valid JSON)", file=sys.stderr)
    if not done:
        print("The stream ended before the provider said it was finished; the reply may be cut off.", file=sys.stderr)
        return 1
    return 0

if __name__ == "__main__":
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        print("\nStopped.", file=sys.stderr)
        sys.exit(130)
