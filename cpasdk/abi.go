package cpasdk

import "encoding/json"

const (
	// ABIVersion is the CLIProxyAPI v8 native C ABI version.
	ABIVersion uint32 = 1
	// SchemaVersion uses v6+ so management JSON responses are not HTML-escaped.
	SchemaVersion uint32 = 6
)

const (
	MethodPluginRegister    = "plugin.register"
	MethodPluginQuiesce     = "plugin.quiesce"
	MethodPluginReconfigure = "plugin.reconfigure"
	MethodPluginShutdown    = "plugin.shutdown"

	MethodUsageHandle = "usage.handle"

	MethodManagementRegister = "management.register"
	MethodManagementHandle   = "management.handle"

	MethodHostHTTPDo               = "host.http.do"
	MethodHostHTTPOperationOpen    = "host.http.operation_open"
	MethodHostHTTPCancel           = "host.http.cancel"
	MethodHostLog                  = "host.log"
	MethodHostAuthList             = "host.auth.list"
	MethodHostAuthGet              = "host.auth.get"
	MethodHostAuthSave             = "host.auth.save"
	MethodHostRoutingResetCooldown = "host.routing.reset_cooldown"
	MethodHostModelExecute         = "host.model.execute"
	MethodHostModelCatalog         = "host.model.catalog"
)

type Envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

type Error struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	Retryable  bool   `json:"retryable,omitempty"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}
