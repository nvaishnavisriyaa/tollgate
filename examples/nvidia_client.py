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

import requests


def main() -> int:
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

    print(f"[backend: {resp.headers.get('X-Tollgate-Backend', 'none')}, "
          f"request id: {resp.headers.get('X-Request-Id', '?')}]", file=sys.stderr)
    if resp.status_code != 200:
        # Gateway errors (401 bad key, 429 rate limited, 400 guardrails) and
        # provider errors (e.g. 401 when NVIDIA_API_KEY is unset) land here.
        print(f"HTTP {resp.status_code}: {resp.text}", file=sys.stderr)
        if resp.status_code == 429:
            print(f"Retry after {resp.headers.get('Retry-After')}s.", file=sys.stderr)
        return 1

    if not stream:
        msg = resp.json()["choices"][0]["message"]
        if msg.get("reasoning_content"):
            print("--- thinking ---\n" + msg["reasoning_content"] + "\n--- answer ---")
        print(msg.get("content", ""))
        return 0

    # Server-Sent Events: one "data: {json}" line per chunk, ending with "data: [DONE]".
    section = None
    for line in resp.iter_lines(decode_unicode=True):
        if not line or not line.startswith("data:"):
            continue
        data = line[len("data:"):].strip()
        if data == "[DONE]":
            break
        chunk = json.loads(data)
        for choice in chunk.get("choices", []):
            delta = choice.get("delta", {})
            for key, label in (("reasoning_content", "thinking"), ("content", "answer")):
                text = delta.get(key)
                if text:
                    if section != label:
                        print(f"\n--- {label} ---", flush=True)
                        section = label
                    print(text, end="", flush=True)
    print()
    return 0


if __name__ == "__main__":
    sys.exit(main())
