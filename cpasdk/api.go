package cpasdk

import (
	"encoding/json"
	"net/http"
	"net/url"
	"time"
)

const (
	ConfigFieldTypeString  = "string"
	ConfigFieldTypeInteger = "integer"
	ConfigFieldTypeBoolean = "boolean"
	ConfigFieldTypeEnum    = "enum"
)

// ConfigField matches github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi.ConfigField.
// Note: CLIProxyAPI defines these structs without json tags (PascalCase wire fields).
type ConfigField struct {
	Name        string
	Type        string
	Default     any
	EnumValues  []string
	Description string
}

// Metadata matches github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi.Metadata.
type Metadata struct {
	Name             string
	Version          string
	Author           string
	GitHubRepository string
	Logo             string
	ConfigFields     []ConfigField
}

// RegisterResponse matches internal/pluginhost.rpcRegistration.
type RegisterResponse struct {
	SchemaVersion uint32          `json:"schema_version"`
	Metadata      Metadata        `json:"metadata"`
	Capabilities  map[string]bool `json:"capabilities"`
}

// HostAuthFileEntry matches sdk/pluginapi.HostAuthFileEntry.
type HostAuthFileEntry struct {
	ID            string    `json:"id,omitempty"`
	AuthIndex     string    `json:"auth_index,omitempty"`
	Name          string    `json:"name"`
	Type          string    `json:"type,omitempty"`
	Provider      string    `json:"provider,omitempty"`
	Label         string    `json:"label,omitempty"`
	Status        string    `json:"status,omitempty"`
	StatusMessage string    `json:"status_message,omitempty"`
	Disabled      bool      `json:"disabled,omitempty"`
	Unavailable   bool      `json:"unavailable,omitempty"`
	RuntimeOnly   bool      `json:"runtime_only,omitempty"`
	Source        string    `json:"source,omitempty"`
	Path          string    `json:"path,omitempty"`
	Email         string `json:"email,omitempty"`
	ProjectID     string `json:"project_id,omitempty"`
}

type HostAuthListResponse struct {
	Files []HostAuthFileEntry `json:"files"`
}

type HostAuthGetRequest struct {
	AuthIndex string `json:"auth_index"`
}

type HostAuthGetResponse struct {
	AuthIndex string          `json:"auth_index"`
	Name      string          `json:"name,omitempty"`
	Path      string          `json:"path,omitempty"`
	JSON      json.RawMessage `json:"json"`
}

type HostAuthSaveRequest struct {
	Name string          `json:"name"`
	JSON json.RawMessage `json:"json"`
}

type HostAuthSaveResponse struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type HostRoutingResetCooldownRequest struct {
	AuthIndex string `json:"auth_index"`
}

// HostModelExecutionRequest matches sdk/pluginapi.HostModelExecutionRequest (snake_case wire fields).
type HostModelExecutionRequest struct {
	EntryProtocol  string      `json:"entry_protocol"`
	ExitProtocol   string      `json:"exit_protocol"`
	Model          string      `json:"model"`
	Stream         bool        `json:"stream"`
	Body           []byte      `json:"body"`
	Headers        http.Header `json:"headers"`
	Query          url.Values  `json:"query"`
	Alt            string      `json:"alt,omitempty"`
	ForcedProvider string      `json:"forced_provider,omitempty"`
	AuthID         string      `json:"auth_id,omitempty"`
	ProxyURL       string      `json:"proxy_url,omitempty"`
}

// HostModelExecutionResponse matches sdk/pluginapi.HostModelExecutionResponse (snake_case wire fields).
type HostModelExecutionResponse struct {
	StatusCode int         `json:"status_code"`
	Headers    http.Header `json:"headers"`
	Body       []byte      `json:"body"`
}

// HostModelCatalogRequest matches sdk/pluginapi.HostModelCatalogRequest (snake_case wire fields).
type HostModelCatalogRequest struct {
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
}

// HostModelCatalogEntry matches sdk/pluginapi.HostModelCatalogEntry (snake_case wire fields).
type HostModelCatalogEntry struct {
	ID          string `json:"id"`
	OwnedBy     string `json:"owned_by,omitempty"`
	Type        string `json:"type,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	Name        string `json:"name,omitempty"`
}

// HostModelCatalogResponse matches sdk/pluginapi.HostModelCatalogResponse (snake_case wire fields).
type HostModelCatalogResponse struct {
	Models []HostModelCatalogEntry `json:"models"`
}

// HTTPResponse matches sdk/pluginapi.HTTPResponse (PascalCase wire fields).
type HTTPResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

// UsageDetail matches sdk/pluginapi.UsageDetail (PascalCase wire fields).
type UsageDetail struct {
	InputTokens         int64
	OutputTokens        int64
	ReasoningTokens     int64
	CachedTokens        int64
	CacheReadTokens     int64
	CacheCreationTokens int64
	TotalTokens         int64
}

// UsageRecord matches sdk/pluginapi.UsageRecord (flat PascalCase wire payload).
type UsageRecord struct {
	RequestID       string
	TraceID         string
	Provider        string
	Model           string
	Alias           string
	AuthID          string
	AuthIndex       string
	AuthType        string
	Generate        *bool
	RequestedAt     time.Time
	Failed          bool
	Failure         UsageFailure
	Detail          UsageDetail
	ResponseHeaders http.Header
}

// UsageFailure matches sdk/pluginapi.UsageFailure.
type UsageFailure struct {
	StatusCode int
	Body       string
}

// ManagementRouteDescriptor matches sdk/pluginapi.ManagementRoute.
type ManagementRouteDescriptor struct {
	Method      string
	Path        string
	Menu        string
	Description string
}

// ResourceRouteDescriptor matches sdk/pluginapi.ResourceRoute.
type ResourceRouteDescriptor struct {
	Path        string
	Menu        string
	Description string
}

// ManagementRegisterResponse matches internal/pluginhost.rpcManagementRegistrationResponse.
type ManagementRegisterResponse struct {
	Routes    []ManagementRouteDescriptor `json:"routes,omitempty"`
	Resources []ResourceRouteDescriptor   `json:"resources,omitempty"`
}

// ManagementRequest matches sdk/pluginapi.ManagementRequest.
type ManagementRequest struct {
	Method         string
	Path           string
	Headers        http.Header
	Query          url.Values
	Body           []byte
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

// ManagementResponse matches sdk/pluginapi.ManagementResponse.
type ManagementResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}
