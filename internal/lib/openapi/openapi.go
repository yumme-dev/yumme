// Package openapi generates a deterministic OpenAPI 3.1.0 JSON document from an
// explicit allowlist of ConnectRPC service descriptors plus a caller-supplied
// list of non-Connect HTTP/WS extra routes.
//
// The package is pure Go: it depends only on the standard library and
// google.golang.org/protobuf reflection. It serves JSON bytes only (no HTML,
// JavaScript or CDN links) so the document stays compatible with a strict
// `script-src 'self'` CSP; the React API docs page is a separate consumer.
//
// Determinism: services, methods, schemas, paths, tags and property maps are
// emitted in sorted order, so two Build invocations with identical options
// produce byte-identical JSON and therefore an identical ETag.
package openapi

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// openapiVersion is the fixed OpenAPI version emitted by Build.
const openapiVersion = "3.1.0"

// connectErrorSchemaName is the key of the shared Connect error schema in
// components.schemas. Dots are legal JSON pointer tokens in proto-style names.
const connectErrorSchemaName = "connect.error"

// Security scheme names registered in components.securitySchemes.
const (
	SecuritySchemeAnonymous     = ""
	SecuritySchemeBearer        = "bearerAuth"
	SecuritySchemeSessionCookie = "sessionCookie"
)

// Parameter describes one path/query/header parameter of an ExtraRoute.
type Parameter struct {
	// Name is the parameter name; for `in: path` it must match the {name}
	// template placeholder in ExtraRoute.Path.
	Name string
	// In is the parameter location: "path", "query" or "header".
	In string
	// Description is an optional human-readable description.
	Description string
	// Required marks the parameter as required. Defaults to true for
	// `in: path` parameters regardless of this value.
	Required bool
	// SchemaType is the OpenAPI primitive type of the parameter; defaults
	// to "string" when empty.
	SchemaType string
}

// ExtraRoute describes a non-Connect HTTP/WS endpoint that should appear in
// the generated document next to the reflected ConnectRPC operations.
type ExtraRoute struct {
	// Method is the HTTP method ("GET", "POST", ...); empty means "GET".
	// WebSocket endpoints are documented with GET (the upgrade request).
	Method string
	// Path is the URL path, optionally containing {placeholder} templates.
	Path string
	// Summary is a short one-line description.
	Summary string
	// Description is an optional long description.
	Description string
	// Tag groups the operation in the top-level tags list.
	Tag string
	// Deprecated marks the operation as deprecated.
	Deprecated bool
	// Parameters lists path/query/header parameters.
	Parameters []Parameter
	// RequestContentType, when non-empty, adds a requestBody whose content
	// type is this value and whose schema is an opaque string payload.
	// Leave empty for endpoints without a body (GET, WS upgrade).
	RequestContentType string
	// ResponseDescription overrides the default "OK" response description.
	ResponseDescription string
	// Security lists security scheme names (e.g. "bearerAuth",
	// "sessionCookie") required by this operation. Empty means the
	// operation is documented without an explicit security requirement.
	Security []string
}

// SpecOptions configures Build and Handler.
type SpecOptions struct {
	// Title is the document title; defaults to "Yumme Platform API".
	Title string
	// Version is the API version reported in info.version; defaults to
	// "0.0.0-dev".
	Version string
	// Description is the optional info.description.
	Description string
	// ServerURL, when non-empty, emits a single entry under servers.
	ServerURL string
	// Services is the explicit public allowlist of ConnectRPC service
	// descriptors passed in by the assembly layer. WorkerGateway services
	// (any service whose full name contains "WorkerGateway") are
	// defensively skipped even when present here.
	Services []protoreflect.ServiceDescriptor
	// ConnectPathPrefix is prepended to reflected ConnectRPC paths.
	ConnectPathPrefix string
	// ExtraRoutes lists non-Connect HTTP/WS endpoints to include.
	ExtraRoutes []ExtraRoute
	// MethodSecurity overrides the default security by full RPC path.
	MethodSecurity map[string][]string
	// ExcludedServices lists additional service full names to skip even if
	// they appear in Services.
	ExcludedServices []string
}

// Document is the typed representation of the generated OpenAPI document.
// It marshals (via encoding/json) to exactly the JSON bytes returned by
// Build.
type Document struct {
	OpenAPI    string                 `json:"openapi"`
	Info       infoDoc                `json:"info"`
	Servers    []serverDoc            `json:"servers,omitempty"`
	Tags       []tagDoc               `json:"tags"`
	Paths      map[string]pathItemDoc `json:"paths"`
	Components componentsDoc          `json:"components"`
}

type infoDoc struct {
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Version     string `json:"version"`
}

type serverDoc struct {
	URL string `json:"url"`
}

type tagDoc struct {
	Name string `json:"name"`
}

type pathItemDoc struct {
	Get    *operationDoc `json:"get,omitempty"`
	Put    *operationDoc `json:"put,omitempty"`
	Post   *operationDoc `json:"post,omitempty"`
	Delete *operationDoc `json:"delete,omitempty"`
	Patch  *operationDoc `json:"patch,omitempty"`
}

func (p *pathItemDoc) slot(method string) (**operationDoc, error) {
	switch method {
	case "GET":
		return &p.Get, nil
	case "PUT":
		return &p.Put, nil
	case "POST":
		return &p.Post, nil
	case "DELETE":
		return &p.Delete, nil
	case "PATCH":
		return &p.Patch, nil
	default:
		return nil, fmt.Errorf("openapi: unsupported HTTP method %q for extra route", method)
	}
}

type operationDoc struct {
	OperationID string                 `json:"operationId,omitempty"`
	Summary     string                 `json:"summary,omitempty"`
	Description string                 `json:"description,omitempty"`
	Tags        []string               `json:"tags,omitempty"`
	Deprecated  bool                   `json:"deprecated,omitempty"`
	Parameters  []parameterDoc         `json:"parameters,omitempty"`
	RequestBody *requestBodyDoc        `json:"requestBody,omitempty"`
	Responses   map[string]responseDoc `json:"responses"`
	Security    []map[string][]string  `json:"security,omitempty"`
}

func (o operationDoc) MarshalJSON() ([]byte, error) {
	type alias operationDoc
	if o.Security != nil && len(o.Security) == 0 {
		return json.Marshal(struct {
			alias
			Security []map[string][]string `json:"security"`
		}{
			alias:    alias(o),
			Security: []map[string][]string{},
		})
	}
	return json.Marshal(alias(o))
}

type parameterDoc struct {
	Name        string        `json:"name"`
	In          string        `json:"in"`
	Description string        `json:"description,omitempty"`
	Required    bool          `json:"required,omitempty"`
	Schema      schemaTypeDoc `json:"schema"`
}

type schemaTypeDoc struct {
	Type string `json:"type"`
}

type requestBodyDoc struct {
	Required bool                `json:"required"`
	Content  map[string]mediaDoc `json:"content"`
}

type responseDoc struct {
	Description string              `json:"description"`
	Content     map[string]mediaDoc `json:"content,omitempty"`
}

type mediaDoc struct {
	Schema *schemaDoc `json:"schema,omitempty"`
}

type componentsDoc struct {
	Schemas         map[string]*schemaDoc        `json:"schemas"`
	SecuritySchemes map[string]securitySchemeDoc `json:"securitySchemes"`
}

type securitySchemeDoc struct {
	Type        string `json:"type"`
	Scheme      string `json:"scheme,omitempty"`
	Name        string `json:"name,omitempty"`
	In          string `json:"in,omitempty"`
	Description string `json:"description,omitempty"`
}

// Build generates the OpenAPI 3.1.0 document. It returns the typed document
// and its deterministic marshaled JSON bytes. Build has no global state and
// is safe for concurrent use.
func Build(opts SpecOptions) (*Document, []byte, error) {
	title := opts.Title
	if title == "" {
		title = "Yumme Platform API"
	}
	version := opts.Version
	if version == "" {
		version = "0.0.0-dev"
	}

	excluded := make(map[string]bool, len(opts.ExcludedServices)+1)
	for _, name := range opts.ExcludedServices {
		excluded[name] = true
	}

	reg := newSchemaRegistry()
	paths := make(map[string]pathItemDoc)
	tagSet := make(map[string]bool)

	// Deduplicate service descriptors by full name, drop excluded entries
	// (including any WorkerGateway variant) and sort for determinism.
	type svcEntry struct {
		name string
		desc protoreflect.ServiceDescriptor
	}
	seen := make(map[string]bool)
	services := make([]svcEntry, 0, len(opts.Services))
	for _, sd := range opts.Services {
		if sd.FullName() == "" {
			// Zero-value descriptor (e.g. nil slot in the allowlist); skip.
			continue
		}
		full := string(sd.FullName())
		if seen[full] || excluded[full] || strings.Contains(full, "WorkerGateway") {
			continue
		}
		seen[full] = true
		services = append(services, svcEntry{name: full, desc: sd})
	}
	sort.Slice(services, func(i, j int) bool { return services[i].name < services[j].name })

	defaultSecurity := []map[string][]string{
		{SecuritySchemeBearer: {}},
		{SecuritySchemeSessionCookie: {}},
	}
	for _, svc := range services {
		tagSet[svc.name] = true
		methods := make([]protoreflect.MethodDescriptor, 0, svc.desc.Methods().Len())
		for i := 0; i < svc.desc.Methods().Len(); i++ {
			methods = append(methods, svc.desc.Methods().Get(i))
		}
		sort.Slice(methods, func(i, j int) bool {
			return methods[i].Name() < methods[j].Name()
		})
		for _, md := range methods {
			if md.IsStreamingClient() || md.IsStreamingServer() {
				// Streaming RPCs do not map onto a single JSON
				// request/response pair; document unary methods only.
				continue
			}
			rawPath := "/" + svc.name + "/" + string(md.Name())
			path := strings.TrimRight(opts.ConnectPathPrefix, "/") + rawPath
			item := paths[path]
			if item.Post != nil {
				return nil, nil, fmt.Errorf("openapi: duplicate Connect operation path %q", path)
			}
			inputRef := reg.messageSchema(md.Input())
			outputRef := reg.messageSchema(md.Output())
			security := defaultSecurity
			schemes, ok := opts.MethodSecurity[path]
			if !ok {
				schemes, ok = opts.MethodSecurity[rawPath]
			}
			if ok {
				security = make([]map[string][]string, 0, len(schemes))
				for _, scheme := range schemes {
					if scheme == SecuritySchemeAnonymous {
						security = append(security, map[string][]string{})
						continue
					}
					security = append(security, map[string][]string{scheme: {}})
				}
			}
			item.Post = &operationDoc{
				OperationID: svc.name + "_" + string(md.Name()),
				Tags:        []string{svc.name},
				RequestBody: &requestBodyDoc{
					Required: true,
					Content: map[string]mediaDoc{
						"application/json": {Schema: inputRef},
					},
				},
				Responses: map[string]responseDoc{
					"200": {
						Description: "OK",
						Content: map[string]mediaDoc{
							"application/json": {Schema: outputRef},
						},
					},
					"default": {
						Description: "Connect error",
						Content: map[string]mediaDoc{
							"application/json": {Schema: &schemaDoc{
								Ref: "#/components/schemas/" + connectErrorSchemaName,
							}},
						},
					},
				},
				Security: security,
			}
			paths[path] = item
		}
	}

	// Merge extra routes into the same paths map (sorted afterwards by Go's
	// deterministic map marshaling).
	for _, route := range opts.ExtraRoutes {
		path := route.Path
		if path == "" || !strings.HasPrefix(path, "/") {
			return nil, nil, fmt.Errorf("openapi: extra route path must be absolute, got %q", path)
		}
		method := strings.ToUpper(route.Method)
		if method == "" {
			method = "GET"
		}
		item := paths[path]
		slot, err := item.slot(method)
		if err != nil {
			return nil, nil, fmt.Errorf("openapi: extra route %s %s: %w", method, path, err)
		}
		if *slot != nil {
			return nil, nil, fmt.Errorf("openapi: duplicate operation for %s %s", method, path)
		}
		op := &operationDoc{
			Summary:     route.Summary,
			Description: route.Description,
			Responses: map[string]responseDoc{
				"200": {Description: orDefault(route.ResponseDescription, "OK")},
			},
		}
		if route.Tag != "" {
			op.Tags = []string{route.Tag}
			tagSet[route.Tag] = true
		}
		if route.Deprecated {
			op.Deprecated = true
		}
		if len(route.Parameters) > 0 {
			params := make([]parameterDoc, 0, len(route.Parameters))
			for _, p := range route.Parameters {
				in := strings.ToLower(p.In)
				switch in {
				case "path", "query", "header":
				default:
					return nil, nil, fmt.Errorf("openapi: extra route %s %s: unsupported parameter location %q", method, path, p.In)
				}
				required := p.Required || in == "path"
				schemaType := p.SchemaType
				if schemaType == "" {
					schemaType = "string"
				}
				params = append(params, parameterDoc{
					Name:        p.Name,
					In:          in,
					Description: p.Description,
					Required:    required,
					Schema:      schemaTypeDoc{Type: schemaType},
				})
			}
			sort.Slice(params, func(i, j int) bool { return params[i].Name < params[j].Name })
			op.Parameters = params
		}
		if route.RequestContentType != "" {
			op.RequestBody = &requestBodyDoc{
				Required: true,
				Content: map[string]mediaDoc{
					route.RequestContentType: {Schema: &schemaDoc{Type: "string"}},
				},
			}
		}
		if len(route.Security) > 0 {
			security := make([]map[string][]string, 0, len(route.Security))
			for _, name := range route.Security {
				if name == SecuritySchemeAnonymous {
					security = append(security, map[string][]string{})
					continue
				}
				security = append(security, map[string][]string{name: {}})
			}
			op.Security = security
		}
		*slot = op
		paths[path] = item
	}

	tags := make([]string, 0, len(tagSet))
	for name := range tagSet {
		tags = append(tags, name)
	}
	sort.Strings(tags)
	tagDocs := make([]tagDoc, len(tags))
	for i, name := range tags {
		tagDocs[i] = tagDoc{Name: name}
	}

	doc := &Document{
		OpenAPI: openapiVersion,
		Info: infoDoc{
			Title:       title,
			Description: opts.Description,
			Version:     version,
		},
		Tags:  tagDocs,
		Paths: paths,
		Components: componentsDoc{
			Schemas: reg.schemas,
			SecuritySchemes: map[string]securitySchemeDoc{
				SecuritySchemeBearer: {
					Type:        "http",
					Scheme:      "bearer",
					Description: "Bearer token authentication (worker enrollment token or user API token).",
				},
				SecuritySchemeSessionCookie: {
					Type:        "apiKey",
					Name:        "yumme_session",
					In:          "cookie",
					Description: "Browser session cookie authentication.",
				},
			},
		},
	}
	// Register the shared Connect error schema.
	reg.schemas[connectErrorSchemaName] = &schemaDoc{
		Type: "object",
		Properties: map[string]*schemaDoc{
			"code": {
				Type: "string",
				Enum: connectErrorCodes(),
			},
			"message": {Type: "string"},
		},
	}
	if opts.ServerURL != "" {
		doc.Servers = []serverDoc{{URL: opts.ServerURL}}
	}

	body, err := json.Marshal(doc)
	if err != nil {
		return nil, nil, fmt.Errorf("openapi: marshal document: %w", err)
	}
	return doc, body, nil
}

func orDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// connectErrorCodes returns the canonical Connect error code names in spec
// order (deterministic, not alphabetical).
func connectErrorCodes() []string {
	return []string{
		"canceled",
		"unknown",
		"invalid_argument",
		"deadline_exceeded",
		"not_found",
		"already_exists",
		"permission_denied",
		"resource_exhausted",
		"failed_precondition",
		"aborted",
		"out_of_range",
		"unimplemented",
		"internal",
		"unavailable",
		"data_loss",
	}
}
