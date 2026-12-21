#!/usr/bin/env python3
"""A door that forwards blindly, for the red half of test_door.py: every method
and path goes to the hub with the caller's headers, and the hub's answer comes
back as it is. It is what the public port would be without door.py. Never
deploy it."""

from aiohttp import ClientSession, ClientTimeout, web

HOP = {"connection", "keep-alive", "transfer-encoding", "te", "upgrade", "host", "content-length",
       "content-encoding"}


def make_app(settings):
    hub = settings.hub

    async def forward(r):
        body = await r.read()
        headers = {k: v for k, v in r.headers.items() if k.lower() not in HOP}
        async with ClientSession(timeout=ClientTimeout(total=None), auto_decompress=True) as session:
            async with session.request(r.method, hub + r.path_qs, data=body, headers=headers,
                                       allow_redirects=False) as upstream:
                out = web.StreamResponse(status=upstream.status, headers={
                    k: v for k, v in upstream.headers.items() if k.lower() not in HOP})
                await out.prepare(r)
                try:
                    async for chunk in upstream.content.iter_any():
                        await out.write(chunk)
                except Exception:
                    pass
                return out

    app = web.Application(client_max_size=32 * 1024 * 1024)
    app.router.add_route("*", "/{path:.*}", forward)
    return app
