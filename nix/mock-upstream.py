"""Fake upstreams for the VM test: an OpenAI/Anthropic-compatible server and
models.dev on port 9000, and auth.x.ai, api.x.ai and the Grok billing proxy
for one SuperGrok account on port 9001."""

import json
import threading
from datetime import datetime, timedelta, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlsplit

PRICES = {
    "mockai": {"models": {"tiny": {"id": "tiny", "cost": {"input": 1, "output": 2, "cache_read": 0.1}}}},
    "xai": {"models": {"grok-4.6": {"id": "grok-4.6", "cost": {"input": 2, "output": 6, "cache_read": 0.5}}}},
}
CHAT_USAGE = {"prompt_tokens": 12, "completion_tokens": 3, "prompt_tokens_details": {"cached_tokens": 4}}
RESP_USAGE = {"input_tokens": 20, "output_tokens": 5, "input_tokens_details": {"cached_tokens": 0}}

GROK_TOKEN = "grok-access-1"
BAD_KEY = {"code": "invalid-argument", "error": "Incorrect API key provided. You can obtain an API key from https://console.x.ai."}
# Rows as api.x.ai lists them: a text model and an image model.
GROK_MODELS = [
    {"id": "grok-4.6", "context_length": 500000, "created": 1785974400, "object": "model", "owned_by": "xai",
     "prompt_text_token_price": 20000, "completion_text_token_price": 60000},
    {"id": "grok-imagine-image", "context_length": 16000, "created": 1769558400, "object": "model", "owned_by": "xai",
     "image_price": 200000000},
]


def sse(events):
    return "".join(f"data: {json.dumps(e)}\n\n" for e in events) + "data: [DONE]\n\n"


def anthropic_sse(model):
    events = [
        ("message_start", {"type": "message_start", "message": {"id": "msg_1", "type": "message", "role": "assistant", "model": model, "content": [], "usage": {"input_tokens": 9, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0, "output_tokens": 1}}}),
        ("content_block_start", {"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}}),
        ("content_block_delta", {"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": "hello"}}),
        ("content_block_stop", {"type": "content_block_stop", "index": 0}),
        ("message_delta", {"type": "message_delta", "delta": {"stop_reason": "end_turn"}, "usage": {"output_tokens": 2}}),
        ("message_stop", {"type": "message_stop"}),
    ]
    return "".join(f"event: {n}\ndata: {json.dumps(d)}\n\n" for n, d in events)


class Base(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def send(self, status, body, ctype="application/json"):
        data = body.encode() if isinstance(body, str) else json.dumps(body).encode()
        self.send_response(status)
        self.send_header("content-type", ctype)
        self.send_header("content-length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)


class Handler(Base):
    def do_GET(self):
        path = urlsplit(self.path).path
        if path == "/v1/models":
            return self.send(200, {"object": "list", "data": [{"id": "tiny", "object": "model"}]})
        if path == "/api.json":
            return self.send(200, PRICES)
        self.send(404, {"error": {"message": "not found"}})

    def do_POST(self):
        path = urlsplit(self.path).path
        body = json.loads(self.rfile.read(int(self.headers.get("content-length", 0))) or b"{}")
        model, stream = body.get("model"), body.get("stream", False)
        if model != "tiny":
            return self.send(404, {"error": {"message": f"unknown model {model}"}})
        if path == "/v1/chat/completions":
            if not stream:
                return self.send(200, {"id": "c1", "object": "chat.completion", "model": model, "choices": [{"index": 0, "message": {"role": "assistant", "content": "hello"}, "finish_reason": "stop"}], "usage": CHAT_USAGE})
            chunks = [{"id": "c1", "object": "chat.completion.chunk", "choices": [{"index": 0, "delta": {"content": "hello"}}]}]
            if body.get("stream_options", {}).get("include_usage"):
                chunks.append({"id": "c1", "object": "chat.completion.chunk", "choices": [], "usage": CHAT_USAGE})
            return self.send(200, sse(chunks), "text/event-stream")
        if path == "/v1/responses":
            done = {"type": "response.completed", "response": {"id": "r1", "status": "completed", "model": model, "usage": RESP_USAGE}}
            return self.send(200, sse([{"type": "response.output_text.delta", "delta": "hello"}, done]), "text/event-stream")
        if path == "/v1/messages":
            return self.send(200, anthropic_sse(model), "text/event-stream")
        self.send(404, {"error": {"message": "not found"}})


class XAI(Base):
    polls = 0

    def authorized(self):
        return self.headers.get("authorization") == f"Bearer {GROK_TOKEN}"

    def do_GET(self):
        if self.path == "/.well-known/openid-configuration":
            base = f"http://{self.headers['host']}"
            return self.send(200, {"issuer": base, "token_endpoint": f"{base}/oauth2/token"})
        if not self.authorized():
            return self.send(400, BAD_KEY)
        if self.path == "/oauth2/userinfo":
            return self.send(200, {"sub": "grok-user-1", "email": "grok@example.com", "email_verified": True})
        if self.path == "/v1/models":
            return self.send(200, {"data": GROK_MODELS})
        if self.path == "/v1/billing?format=credits":
            now = datetime.now(timezone.utc)
            period = {"type": "USAGE_PERIOD_TYPE_WEEKLY", "start": (now - timedelta(days=4)).isoformat(), "end": (now + timedelta(days=3)).isoformat()}
            return self.send(200, {"config": {"currentPeriod": period, "creditUsagePercent": 25.0, "productUsage": [{"product": "Api", "usagePercent": 25.0}]}})
        self.send(404, {"code": "not-found", "error": "not found"})

    def do_POST(self):
        raw = self.rfile.read(int(self.headers.get("content-length", 0)))
        if self.path == "/oauth2/device/code":
            return self.send(200, {"device_code": "grok-device-1", "user_code": "GROK-1234", "verification_uri": "https://accounts.x.ai/device", "interval": 1, "expires_in": 600})
        if self.path == "/oauth2/token":
            form = parse_qs(raw.decode())
            if form.get("grant_type") == ["urn:ietf:params:oauth:grant-type:device_code"]:
                XAI.polls += 1
                if XAI.polls == 1:
                    return self.send(400, {"error": "authorization_pending"})
            return self.send(200, {"access_token": GROK_TOKEN, "refresh_token": "grok-refresh-1", "expires_in": 21600, "token_type": "Bearer"})
        if self.path == "/v1/responses":
            if not self.authorized():
                return self.send(400, BAD_KEY)
            model = json.loads(raw or b"{}").get("model")
            if model != "grok-4.6":
                return self.send(404, {"code": "not-found", "error": f"The model {model} does not exist or your team does not have access to it."})
            done = {"type": "response.completed", "response": {"id": "r2", "status": "completed", "model": model, "usage": RESP_USAGE}}
            return self.send(200, sse([{"type": "response.output_text.delta", "delta": "hello"}, done]), "text/event-stream")
        self.send(404, {"code": "not-found", "error": "not found"})


threading.Thread(target=ThreadingHTTPServer(("127.0.0.1", 9001), XAI).serve_forever, daemon=True).start()
ThreadingHTTPServer(("127.0.0.1", 9000), Handler).serve_forever()
