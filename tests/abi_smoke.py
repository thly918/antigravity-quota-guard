#!/usr/bin/env python3
"""C ABI smoke test for antigravity-quota-guard native plugin."""

import ctypes
import json
import sys
import tempfile
from pathlib import Path


class ClipProxyBuffer(ctypes.Structure):
    _fields_ = [("ptr", ctypes.c_void_p), ("len", ctypes.c_size_t)]


HOST_CALL_FN = ctypes.CFUNCTYPE(
    ctypes.c_int,
    ctypes.c_void_p,
    ctypes.c_char_p,
    ctypes.POINTER(ctypes.c_uint8),
    ctypes.c_size_t,
    ctypes.POINTER(ClipProxyBuffer),
)
HOST_FREE_FN = ctypes.CFUNCTYPE(None, ctypes.c_void_p, ctypes.c_size_t)


class ClipProxyHostAPI(ctypes.Structure):
    _fields_ = [
        ("abi_version", ctypes.c_uint32),
        ("host_ctx", ctypes.c_void_p),
        ("call", HOST_CALL_FN),
        ("free_buffer", HOST_FREE_FN),
    ]


PLUGIN_CALL_FN = ctypes.CFUNCTYPE(
    ctypes.c_int,
    ctypes.c_char_p,
    ctypes.POINTER(ctypes.c_uint8),
    ctypes.c_size_t,
    ctypes.POINTER(ClipProxyBuffer),
)
PLUGIN_FREE_FN = ctypes.CFUNCTYPE(None, ctypes.c_void_p, ctypes.c_size_t)
PLUGIN_SHUTDOWN_FN = ctypes.CFUNCTYPE(None)


class ClipProxyPluginAPI(ctypes.Structure):
    _fields_ = [
        ("abi_version", ctypes.c_uint32),
        ("call", PLUGIN_CALL_FN),
        ("free_buffer", PLUGIN_FREE_FN),
        ("shutdown", PLUGIN_SHUTDOWN_FN),
    ]


_ALLOCATIONS = {}


@HOST_CALL_FN
def host_call(ctx, method, data, length, out_buf):
    name = method.decode("utf-8")
    if name == "host.auth.list":
        payload = json.dumps({"ok": True, "result": {"files": []}}).encode("utf-8")
    else:
        payload = json.dumps({"ok": True, "result": {}}).encode("utf-8")
    buf = ctypes.create_string_buffer(payload)
    ptr = ctypes.addressof(buf)
    _ALLOCATIONS[ptr] = buf
    out_buf.contents.ptr = ptr
    out_buf.contents.len = len(payload)
    return 0


@HOST_FREE_FN
def host_free(ptr, length):
    _ALLOCATIONS.pop(ptr, None)


def invoke(plugin_api, method: str, payload: dict):
    raw = json.dumps(payload).encode("utf-8")
    arr = (ctypes.c_uint8 * len(raw)).from_buffer_copy(raw)
    out = ClipProxyBuffer()
    rc = plugin_api.call(method.encode("utf-8"), arr, len(raw), ctypes.byref(out))
    assert rc == 0, f"{method} returned {rc}"
    assert out.ptr and out.len > 0, f"{method} returned empty buffer"
    try:
        body = ctypes.string_at(out.ptr, out.len).decode("utf-8")
    finally:
        plugin_api.free_buffer(out.ptr, out.len)
    env = json.loads(body)
    assert env.get("ok") is True, f"{method} failed: {env}"
    return env.get("result")


def main():
    if len(sys.argv) != 2:
        raise SystemExit("usage: abi_smoke.py <path-to-plugin-lib>")
    lib_path = Path(sys.argv[1]).resolve()
    lib = ctypes.CDLL(str(lib_path))
    lib.cliproxy_plugin_init.argtypes = [
        ctypes.POINTER(ClipProxyHostAPI),
        ctypes.POINTER(ClipProxyPluginAPI),
    ]
    lib.cliproxy_plugin_init.restype = ctypes.c_int

    host_api = ClipProxyHostAPI(1, None, host_call, host_free)
    plugin_api = ClipProxyPluginAPI()
    rc = lib.cliproxy_plugin_init(ctypes.byref(host_api), ctypes.byref(plugin_api))
    assert rc == 0, f"cliproxy_plugin_init failed: {rc}"
    assert plugin_api.abi_version == 1

    with tempfile.TemporaryDirectory() as tmp:
        cfg_yaml = f"state_file: {tmp}/state.json\n".encode("utf-8")
        import base64

        reg = invoke(
            plugin_api,
            "plugin.register",
            {"config_yaml": base64.b64encode(cfg_yaml).decode("ascii"), "schema_version": 16},
        )
        assert reg["schema_version"] == 6, reg
        assert reg["capabilities"]["usage_plugin"] is True
        assert reg["capabilities"]["management_api"] is True
        assert reg["metadata"]["Name"] == "Antigravity Quota Guard"
        assert len(reg["metadata"]["ConfigFields"]) >= 5

        mgmt = invoke(plugin_api, "management.register", {})
        assert len(mgmt["routes"]) == 7, mgmt
        assert len(mgmt["resources"]) == 1, mgmt

        status = invoke(
            plugin_api,
            "management.handle",
            {"Method": "GET", "Path": "/v0/management/plugins/antigravity-quota-guard/status"},
        )
        assert status["StatusCode"] == 200, status

        ws_body = json.dumps({
            "prework_enabled": True,
            "weekly_reset_enabled": True,
            "timezone": "Asia/Shanghai",
            "prework_time": "05:00",
            "prework_days": "mon-fri",
            "prework_mode": "single",
            "prework_count": 2,
            "stagger_minutes": 15,
        }).encode("utf-8")
        ws_resp = invoke(
            plugin_api,
            "management.handle",
            {
                "Method": "POST",
                "Path": "/v0/management/plugins/antigravity-quota-guard/warmup-settings",
                "Body": base64.b64encode(ws_body).decode("ascii"),
            },
        )
        assert ws_resp["StatusCode"] == 200, ws_resp

        shell = invoke(
            plugin_api,
            "management.handle",
            {"Method": "GET", "Path": "/v0/resource/plugins/antigravity-quota-guard/status"},
        )
        assert shell["StatusCode"] == 200, shell

        plugin_api.shutdown()
    print(f"ABI smoke test PASSED: {lib_path.name}")


if __name__ == "__main__":
    main()
