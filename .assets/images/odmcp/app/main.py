import contextlib
import json
import os
import time

import httpx
from fastapi import FastAPI, Request
from fastapi.responses import JSONResponse, RedirectResponse, Response
from mcp.server.mcpserver import MCPServer
from mcp.server.transport_security import TransportSecuritySettings

OD_BASE = os.environ.get("OD_BASE", "http://opendesign-open-design.opendesign.svc.cluster.local").rstrip("/")
DEFAULT_PROJECT = os.environ.get("OD_PROJECT", "")
ENTRY_FILE = os.environ.get("OD_ENTRY_FILE", "strands-app.html")
ALLOWED_HOSTS = os.environ.get("OD_ALLOWED_HOSTS", "")
TOKEN = os.environ.get("OD_TOKEN", "")
PROMPT_TIMEOUT = float(os.environ.get("OD_PROMPT_TIMEOUT", "900"))

client = httpx.AsyncClient(base_url=OD_BASE, timeout=httpx.Timeout(60.0, connect=10.0))

mcp = MCPServer(
    name="opendesign",
    title="OpenDesign",
    instructions=(
        "Interact with the in-cluster OpenDesign app: list/read/write project files and "
        "send prompts to its design agent. Prompts start a real agent run and can rewrite "
        "files; writing a file overwrites it in place."
    ),
)


async def _get(path: str) -> httpx.Response:
    return await client.get(path)


async def list_files(project: str | None = None) -> dict:
    resp = await client.get(f"/api/projects/{project or DEFAULT_PROJECT}/files")
    resp.raise_for_status()
    return resp.json()


async def snapshot(project: str | None = None) -> dict:
    data = await list_files(project)
    return {f.get("name"): f.get("size") for f in data.get("files", [])}


def changed(before: dict, after: dict) -> list:
    return sorted(n for n in set(before) | set(after) if before.get(n) != after.get(n))


async def read_file(name: str, project: str | None = None) -> str:
    resp = await client.get(f"/api/projects/{project or DEFAULT_PROJECT}/raw/{name}")
    resp.raise_for_status()
    return resp.text


async def write_file(name: str, content: str, project: str | None = None) -> dict:
    resp = await client.post(
        f"/api/projects/{project or DEFAULT_PROJECT}/files",
        json={"name": name, "content": content},
    )
    resp.raise_for_status()
    return {"name": name, "bytes": len(content.encode()), "status": resp.status_code}


async def latest_conversation(project: str | None = None) -> str | None:
    """Chat requires a conversation with a persisted task mapping, so resolve one."""
    pid = project or DEFAULT_PROJECT
    resp = await client.get(f"/api/projects/{pid}/conversations")
    if resp.status_code == 200:
        items = resp.json().get("conversations") or []
        if items:
            return items[0].get("id")
    created = await client.post(f"/api/projects/{pid}/conversations", json={})
    if created.status_code == 200:
        return (created.json().get("conversation") or {}).get("id")
    created.raise_for_status()
    return None


async def run_prompt(
    message: str,
    project: str | None = None,
    conversation_id: str | None = None,
    timeout_s: float | None = None,
) -> dict:
    """Start an agent run and consume its event stream until it ends."""
    body: dict = {"message": message, "projectId": project or DEFAULT_PROJECT}
    conversation_id = conversation_id or await latest_conversation(project)
    if conversation_id:
        body["conversationId"] = conversation_id
    deadline = time.monotonic() + (timeout_s or PROMPT_TIMEOUT)
    run_id = None
    events: list = []
    terminal = None
    finished = False
    async with client.stream(
        "POST", "/api/chat", json=body, headers={"accept": "text/event-stream"}, timeout=None
    ) as resp:
        if resp.status_code >= 400:
            payload = (await resp.aread()).decode(errors="replace")[:800]
            raise RuntimeError(f"chat rejected: {resp.status_code} {payload}")
        async for line in resp.aiter_lines():
            if time.monotonic() > deadline:
                break
            if not line.startswith("data:"):
                continue
            raw = line[5:].strip()
            if not raw or raw == "[DONE]":
                continue
            try:
                event = json.loads(raw)
            except json.JSONDecodeError:
                continue
            events.append(event)
            if not run_id:
                for key in ("runId", "run_id"):
                    if isinstance(event.get(key), str):
                        run_id = event[key]
                        break
            kind = event.get("kind") or event.get("type") or event.get("event") or ""
            if "terminalAt" in event or kind in (
                "end",
                "done",
                "run_end",
                "run_finished",
                "run_completed",
                "error",
                "cancelled",
            ):
                terminal = event
                finished = True
                break
    return {
        "runId": run_id,
        "conversationId": conversation_id,
        "finished": finished,
        "timedOut": not finished,
        "status": None if terminal is None else terminal.get("status"),
        "artifacts": [] if terminal is None else terminal.get("artifactPaths", []),
        "eventCount": len(events),
        "events": events[-40:],
    }


async def run_status(run_id: str) -> dict:
    resp = await client.get(f"/api/runs/{run_id}")
    resp.raise_for_status()
    return resp.json()


async def cancel_run(run_id: str) -> dict:
    resp = await client.post(f"/api/runs/{run_id}/cancel", json={})
    return {"status": resp.status_code, "body": resp.text[:400]}


def mockup_url(project: str | None = None, file: str | None = None) -> str:
    query = []
    if project:
        query.append(f"project={project}")
    if file:
        query.append(f"file={file}")
    suffix = "?" + "&".join(query) if query else ""
    return f"/mockup{suffix}"


@mcp.tool()
async def od_list_files(project: str | None = None) -> dict:
    """List files in an OpenDesign project (name + size)."""
    data = await list_files(project)
    files = data.get("files", data) if isinstance(data, dict) else data
    return {"files": [{"name": f.get("name"), "size": f.get("size")} for f in files]}


@mcp.tool()
async def od_read_file(name: str, project: str | None = None, max_bytes: int = 60000) -> dict:
    """Read one project file as text, truncated to max_bytes.

    Entry files are large (hundreds of KB) and an MCP response above ~1 MiB
    breaks the client's event stream, so the body is capped by default. Use the
    returned offset/next hint to page, or GET /raw/<name> for the whole file.
    """
    body = await read_file(name, project)
    raw = body.encode()
    head = raw[:max_bytes].decode(errors="replace")
    return {
        "name": name,
        "size": len(raw),
        "returnedBytes": len(head.encode()),
        "truncated": len(raw) > max_bytes,
        "content": head,
    }


@mcp.tool()
async def od_write_file(name: str, content: str, project: str | None = None) -> dict:
    """Overwrite a project file in place (upsert). Visible immediately from /raw/<name>."""
    return await write_file(name, content, project)


@mcp.tool()
async def od_prompt(
    message: str,
    project: str | None = None,
    conversation_id: str | None = None,
    timeout_s: float = 900,
) -> dict:
    """Send a prompt to the project's design agent and wait for the run to end.

    Returns the run id, whether it finished, and the tail of the event stream.
    Use od_run with the run id to inspect the final result, or od_list_files to
    see what changed.
    """
    before = await snapshot(project)
    result = await run_prompt(message, project, conversation_id, timeout_s)
    result["changedFiles"] = changed(before, await snapshot(project))
    result["mockupUrl"] = mockup_url(project)
    return result


@mcp.tool()
async def od_run(run_id: str) -> dict:
    """Status and result of a run by id."""
    return await run_status(run_id)


@mcp.tool()
async def od_cancel_run(run_id: str) -> dict:
    """Cancel a running agent run."""
    return await cancel_run(run_id)


@mcp.tool()
async def od_mockup_url(project: str | None = None, file: str | None = None) -> dict:
    """Public read-only URL that always renders the current project file."""
    return {"url": mockup_url(project, file or ENTRY_FILE)}


@contextlib.asynccontextmanager
async def lifespan(_: FastAPI):
    async with mcp.session_manager.run():
        yield
    await client.aclose()


def transport_security() -> TransportSecuritySettings:
    """Accept only the Host values this endpoint is actually published under.

    The MCP transport rejects unknown Host headers as a DNS-rebinding guard, and
    behind a gateway the request carries the public name rather than a loopback
    address, so the names come from config instead of being guessed.
    """
    hosts = [h.strip() for h in ALLOWED_HOSTS.split(",") if h.strip()]
    if not hosts:
        return TransportSecuritySettings(enable_dns_rebinding_protection=False)
    return TransportSecuritySettings(
        enable_dns_rebinding_protection=True, allowed_hosts=hosts
    )


app = FastAPI(title="opendesign-mcp", lifespan=lifespan)
app.mount(
    "/mcp",
    mcp.streamable_http_app(
        streamable_http_path="/", transport_security=transport_security()
    ),
)


@app.middleware("http")
async def require_token(request: Request, call_next):
    path = request.url.path
    mutating = request.method not in ("GET", "HEAD", "OPTIONS")
    guarded = path.startswith("/mcp") or mutating
    if guarded and path != "/healthz":
        if not TOKEN:
            return JSONResponse({"error": "write token not configured"}, status_code=403)
        supplied = (request.headers.get("authorization") or "").removeprefix("Bearer ").strip()
        if supplied != TOKEN:
            return JSONResponse({"error": "unauthorized"}, status_code=401)
    return await call_next(request)


@app.get("/healthz")
async def healthz() -> dict:
    try:
        resp = await _get("/api/projects")
        reachable = resp.status_code < 500
    except httpx.HTTPError:
        reachable = False
    return {"status": "ok" if reachable else "degraded", "opendesign": OD_BASE, "project": DEFAULT_PROJECT}


@app.get("/")
async def root() -> RedirectResponse:
    return RedirectResponse("/mockup")


@app.get("/mockup")
async def mockup(project: str | None = None, file: str | None = None) -> Response:
    try:
        body = await read_file(file or ENTRY_FILE, project)
    except httpx.HTTPStatusError as exc:
        return Response(f"file not found: {exc.response.status_code}", status_code=exc.response.status_code)
    return Response(body, media_type="text/html; charset=utf-8", headers={"cache-control": "no-store"})


@app.get("/files")
async def files_route(project: str | None = None) -> JSONResponse:
    data = await list_files(project)
    return JSONResponse(data)


@app.get("/raw/{name:path}")
async def raw_route(name: str, project: str | None = None) -> Response:
    try:
        body = await read_file(name, project)
    except httpx.HTTPStatusError as exc:
        return Response(f"not found: {exc.response.status_code}", status_code=exc.response.status_code)
    media = "application/octet-stream"
    if name.endswith((".html", ".htm")):
        media = "text/html; charset=utf-8"
    elif name.endswith(".css"):
        media = "text/css; charset=utf-8"
    elif name.endswith(".js"):
        media = "text/javascript; charset=utf-8"
    elif name.endswith(".json"):
        media = "application/json"
    return Response(body, media_type=media, headers={"cache-control": "no-store"})


@app.post("/files")
async def write_route(request: Request) -> JSONResponse:
    payload = await request.json()
    name = payload.get("name")
    content = payload.get("content")
    if not isinstance(name, str) or not isinstance(content, str):
        return JSONResponse({"error": "name and content are required"}, status_code=400)
    return JSONResponse(await write_file(name, content, payload.get("project")))


@app.post("/prompt")
async def prompt_route(request: Request) -> JSONResponse:
    payload = await request.json()
    message = payload.get("message")
    if not isinstance(message, str) or not message.strip():
        return JSONResponse({"error": "message is required"}, status_code=400)
    project = payload.get("project")
    before = await snapshot(project)
    result = await run_prompt(message, project, payload.get("conversationId"), payload.get("timeoutS"))
    result["changedFiles"] = changed(before, await snapshot(project))
    result["mockupUrl"] = mockup_url(project)
    return JSONResponse(result)


@app.get("/runs/{run_id}")
async def run_route(run_id: str) -> JSONResponse:
    return JSONResponse(await run_status(run_id))


@app.post("/runs/{run_id}/cancel")
async def cancel_route(run_id: str) -> JSONResponse:
    return JSONResponse(await cancel_run(run_id))
