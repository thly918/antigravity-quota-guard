package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct {
	void* ptr;
	size_t len;
} cliproxy_buffer;

typedef int (*host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*host_free_fn)(void*, size_t);

typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	host_call_fn call;
	host_free_fn free_buffer;
} cliproxy_host_api;

typedef int (*plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*plugin_free_fn)(void*, size_t);
typedef void (*plugin_shutdown_fn)(void);

typedef struct {
	uint32_t abi_version;
	plugin_call_fn call;
	plugin_free_fn free_buffer;
	plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int cliproxyPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cliproxyPluginFree(void*, size_t);
extern void cliproxyPluginShutdown(void);

static cliproxy_host_api host_api;

static void set_host(cliproxy_host_api* host) {
	host_api = *host;
}

static int host_call(char* method, void* data, size_t len, cliproxy_buffer* out) {
	if (!host_api.call) return 1;
	return host_api.call(host_api.host_ctx, method, (const uint8_t*)data, len, out);
}

static void host_free(cliproxy_buffer out) {
	if (out.ptr && host_api.free_buffer) {
		host_api.free_buffer(out.ptr, out.len);
	}
}
*/
import "C"

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"unsafe"

	"antigravity-quota-guard/cpasdk"
)

const (
	pluginID      = "antigravity-quota-guard"
	pluginVersion = "0.1.0"
	pluginAuthor  = "thly918"
	pluginRepoURL = "https://github.com/thly918/antigravity-quota-guard"
	pluginLogoURL = "https://raw.githubusercontent.com/thly918/antigravity-quota-guard/main/logo.svg"
	maxRPCBytes   = 16 << 20
)

var runtimeState struct {
	sync.RWMutex
	engine *GuardEngine
}

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cliproxy_host_api, out *C.cliproxy_plugin_api) C.int {
	if host == nil || out == nil || uint32(host.abi_version) != cpasdk.ABIVersion {
		return 1
	}
	C.set_host(host)
	out.abi_version = C.uint32_t(cpasdk.ABIVersion)
	out.call = C.plugin_call_fn(C.cliproxyPluginCall)
	out.free_buffer = C.plugin_free_fn(C.cliproxyPluginFree)
	out.shutdown = C.plugin_shutdown_fn(C.cliproxyPluginShutdown)
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, data *C.uint8_t, size C.size_t, out *C.cliproxy_buffer) C.int {
	if out == nil {
		return 1
	}
	out.ptr = nil
	out.len = 0
	if method == nil || size > maxRPCBytes {
		return 1
	}
	var raw []byte
	if size > 0 && data != nil {
		raw = C.GoBytes(unsafe.Pointer(data), C.int(size))
	}
	result, err := dispatch(C.GoString(method), raw)
	envelope := cpasdk.Envelope{OK: err == nil}
	if err != nil {
		envelope.Error = &cpasdk.Error{
			Code:    pluginID + "_error",
			Message: err.Error(),
		}
	} else if result != nil {
		encodedResult, errMarshal := json.Marshal(result)
		if errMarshal != nil {
			envelope.OK = false
			envelope.Error = &cpasdk.Error{
				Code:    pluginID + "_marshal_error",
				Message: errMarshal.Error(),
			}
		} else {
			envelope.Result = encodedResult
		}
	}
	encoded, _ := json.Marshal(envelope)
	out.ptr = C.CBytes(encoded)
	out.len = C.size_t(len(encoded))
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, size C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {
	shutdownEngine()
}

func shutdownEngine() {
	runtimeState.Lock()
	engine := runtimeState.engine
	runtimeState.engine = nil
	runtimeState.Unlock()
	if engine != nil {
		engine.Stop()
	}
}

func currentEngine() *GuardEngine {
	runtimeState.RLock()
	defer runtimeState.RUnlock()
	return runtimeState.engine
}

func negotiateSchemaVersion(hostSchema uint32) uint32 {
	if hostSchema == 0 || hostSchema >= cpasdk.SchemaVersion {
		return cpasdk.SchemaVersion
	}
	return hostSchema
}

func dispatch(method string, raw []byte) (any, error) {
	switch method {
	case cpasdk.MethodPluginRegister, cpasdk.MethodPluginReconfigure:
		var req struct {
			ConfigYAML    []byte `json:"config_yaml"`
			SchemaVersion uint32 `json:"schema_version"`
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &req); err != nil {
				return nil, fmt.Errorf("invalid lifecycle request: %w", err)
			}
		}
		cfg, err := parseConfig(req.ConfigYAML)
		if err != nil {
			return nil, err
		}
		next := NewGuardEngine(cfg, callHost, nil)
		runtimeState.Lock()
		prev := runtimeState.engine
		runtimeState.engine = next
		runtimeState.Unlock()
		if prev != nil {
			prev.Stop()
		}
		next.Start()
		return pluginRegistration(negotiateSchemaVersion(req.SchemaVersion)), nil

	case cpasdk.MethodPluginQuiesce, cpasdk.MethodPluginShutdown:
		shutdownEngine()
		return struct{}{}, nil

	case cpasdk.MethodUsageHandle:
		engine := currentEngine()
		if engine == nil || len(raw) == 0 {
			return struct{}{}, nil
		}
		var rec cpasdk.UsageRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			return struct{}{}, nil
		}
		engine.HandleUsage(rec)
		return struct{}{}, nil

	case cpasdk.MethodManagementRegister:
		return managementRoutes(), nil

	case cpasdk.MethodManagementHandle:
		engine := currentEngine()
		var req cpasdk.ManagementRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return cpasdk.ManagementResponse{
				StatusCode: 400,
				Body:       []byte(`{"error":"invalid management request"}`),
			}, nil
		}
		return handleManagement(engine, req), nil

	default:
		return nil, fmt.Errorf("unsupported method: %s", method)
	}
}

func callHost(method string, request any, result any) error {
	var raw []byte
	var err error
	if request == nil {
		raw = []byte("{}")
	} else {
		raw, err = json.Marshal(request)
		if err != nil {
			return err
		}
	}
	name := C.CString(method)
	defer C.free(unsafe.Pointer(name))

	var data unsafe.Pointer
	if len(raw) > 0 {
		data = C.CBytes(raw)
		defer C.free(data)
	}

	var out C.cliproxy_buffer
	code := C.host_call(name, data, C.size_t(len(raw)), &out)
	defer C.host_free(out)

	if code != 0 || out.ptr == nil || out.len > maxRPCBytes {
		return fmt.Errorf("host callback %s unavailable", method)
	}
	var envelope cpasdk.Envelope
	if errUnmarshal := json.Unmarshal(C.GoBytes(out.ptr, C.int(out.len)), &envelope); errUnmarshal != nil {
		return fmt.Errorf("decode host callback %s: %w", method, errUnmarshal)
	}
	if !envelope.OK {
		if envelope.Error != nil && envelope.Error.Message != "" {
			return errors.New(envelope.Error.Message)
		}
		return fmt.Errorf("host callback %s failed", method)
	}
	if result != nil && len(envelope.Result) > 0 {
		return json.Unmarshal(envelope.Result, result)
	}
	return nil
}

func pluginRegistration(schemaVersion uint32) cpasdk.RegisterResponse {
	return cpasdk.RegisterResponse{
		SchemaVersion: schemaVersion,
		Metadata: cpasdk.Metadata{
			Name:             "Antigravity Quota Guard",
			Version:          pluginVersion,
			Author:           pluginAuthor,
			GitHubRepository: pluginRepoURL,
			Logo:             pluginLogoURL,
			ConfigFields:     configFields(),
		},
		Capabilities: map[string]bool{
			"usage_plugin":   true,
			"management_api": true,
		},
	}
}
