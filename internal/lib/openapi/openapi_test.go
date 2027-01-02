package openapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// platformServices collects every platform.v1 service descriptor from the
// global registry (populated by importing the generated package).
func platformServices(t *testing.T) []protoreflect.ServiceDescriptor {
	t.Helper()
	_ = platformv1.NotificationChannel{} // ensure generated descriptors are registered
	var out []protoreflect.ServiceDescriptor
	protoregistry.GlobalFiles.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		for i := 0; i < fd.Services().Len(); i++ {
			if sd := fd.Services().Get(i); strings.HasPrefix(string(sd.FullName()), "platform.v1.") {
				out = append(out, sd)
			}
		}
		return true
	})
	if len(out) == 0 {
		t.Fatal("no platform.v1 service descriptors registered")
	}
	return out
}

// testRecursiveFile builds a synthetic proto file with self-referential and
// nested messages, a real oneof, an enum, and full scalar coverage.
func testRecursiveFile(t *testing.T) protoreflect.FileDescriptor {
	t.Helper()
	field := func(name string, num int32, typ descriptorpb.FieldDescriptorProto_Type, label descriptorpb.FieldDescriptorProto_Label, typeName string, opts ...func(*descriptorpb.FieldDescriptorProto)) *descriptorpb.FieldDescriptorProto {
		f := &descriptorpb.FieldDescriptorProto{
			Name:     proto.String(name),
			Number:   proto.Int32(num),
			Type:     typ.Enum(),
			Label:    label.Enum(),
			TypeName: proto.String(typeName),
		}
		for _, o := range opts {
			o(f)
		}
		return f
	}
	str := func(name string, num int32, opts ...func(*descriptorpb.FieldDescriptorProto)) *descriptorpb.FieldDescriptorProto {
		return field(name, num, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, "", opts...)
	}

	node := &descriptorpb.DescriptorProto{
		Name: proto.String("Node"),
		Field: []*descriptorpb.FieldDescriptorProto{
			str("name", 1),
			field("children", 2, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, descriptorpb.FieldDescriptorProto_LABEL_REPEATED, "test.Node"),
			field("parent", 3, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, "test.Node"),
			field("index", 4, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, descriptorpb.FieldDescriptorProto_LABEL_REPEATED, "test.Node.IndexEntry"),
			field("kind", 5, descriptorpb.FieldDescriptorProto_TYPE_ENUM, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, "test.Kind"),
			str("nickname", 6, func(f *descriptorpb.FieldDescriptorProto) {
				f.Proto3Optional = proto.Bool(true)
				f.OneofIndex = proto.Int32(0)
			}),
			field("child", 7, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, "test.Node.Child"),
		},
		NestedType: []*descriptorpb.DescriptorProto{
			{
				Name: proto.String("IndexEntry"),
				Field: []*descriptorpb.FieldDescriptorProto{
					str("key", 1),
					field("value", 2, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, "test.Node"),
				},
				Options: &descriptorpb.MessageOptions{MapEntry: proto.Bool(true)},
			},
			{
				Name: proto.String("Child"),
				Field: []*descriptorpb.FieldDescriptorProto{
					str("label", 1),
				},
			},
		},
		// protoc represents proto3 `optional` scalars with a synthetic
		// single-field oneof; protodesc requires it to be declared here.
		OneofDecl: []*descriptorpb.OneofDescriptorProto{
			{Name: proto.String("_nickname")},
		},
	}

	scalars := &descriptorpb.DescriptorProto{
		Name: proto.String("Scalars"),
		Field: []*descriptorpb.FieldDescriptorProto{
			field("i64", 1, descriptorpb.FieldDescriptorProto_TYPE_INT64, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
			field("u64", 2, descriptorpb.FieldDescriptorProto_TYPE_UINT64, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
			field("s64", 3, descriptorpb.FieldDescriptorProto_TYPE_SFIXED64, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
			field("f64", 4, descriptorpb.FieldDescriptorProto_TYPE_FIXED64, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
			field("s32", 5, descriptorpb.FieldDescriptorProto_TYPE_SINT32, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
			field("sf32", 6, descriptorpb.FieldDescriptorProto_TYPE_SFIXED32, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
			field("u32", 7, descriptorpb.FieldDescriptorProto_TYPE_UINT32, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
			field("f32", 8, descriptorpb.FieldDescriptorProto_TYPE_FIXED32, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
			field("fl", 9, descriptorpb.FieldDescriptorProto_TYPE_FLOAT, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
			field("db", 10, descriptorpb.FieldDescriptorProto_TYPE_DOUBLE, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
			field("by", 11, descriptorpb.FieldDescriptorProto_TYPE_BYTES, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
			field("b", 12, descriptorpb.FieldDescriptorProto_TYPE_BOOL, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
			str("s", 13),
		},
	}

	oneofMsg := &descriptorpb.DescriptorProto{
		Name: proto.String("OneofMsg"),
		Field: []*descriptorpb.FieldDescriptorProto{
			str("a", 1, func(f *descriptorpb.FieldDescriptorProto) { f.OneofIndex = proto.Int32(0) }),
			field("b", 2, descriptorpb.FieldDescriptorProto_TYPE_INT64, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, "", func(f *descriptorpb.FieldDescriptorProto) { f.OneofIndex = proto.Int32(0) }),
		},
		OneofDecl: []*descriptorpb.OneofDescriptorProto{
			{Name: proto.String("choice")},
		},
	}

	kindEnum := &descriptorpb.EnumDescriptorProto{
		Name: proto.String("Kind"),
		Value: []*descriptorpb.EnumValueDescriptorProto{
			{Name: proto.String("KIND_UNSPECIFIED"), Number: proto.Int32(0)},
			{Name: proto.String("KIND_A"), Number: proto.Int32(1)},
			{Name: proto.String("KIND_B"), Number: proto.Int32(2)},
		},
	}

	method := func(name, input, output string) *descriptorpb.MethodDescriptorProto {
		return &descriptorpb.MethodDescriptorProto{
			Name:       proto.String(name),
			InputType:  proto.String(input),
			OutputType: proto.String(output),
		}
	}
	svc := &descriptorpb.ServiceDescriptorProto{
		Name: proto.String("EchoService"),
		Method: []*descriptorpb.MethodDescriptorProto{
			method("Echo", "test.Node", "test.Node"),
			method("MakeScalars", "test.Scalars", "test.Scalars"),
			method("UseOneof", "test.OneofMsg", "test.OneofMsg"),
		},
	}

	file := &descriptorpb.FileDescriptorProto{
		Name:        proto.String("test/test.proto"),
		Package:     proto.String("test"),
		Syntax:      proto.String("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{node, scalars, oneofMsg},
		EnumType:    []*descriptorpb.EnumDescriptorProto{kindEnum},
		Service:     []*descriptorpb.ServiceDescriptorProto{svc},
	}
	fd, err := protodesc.NewFile(file, nil)
	if err != nil {
		t.Fatalf("build synthetic file descriptor: %v", err)
	}
	return fd
}

func testOptions(t *testing.T, services []protoreflect.ServiceDescriptor, extras ...ExtraRoute) SpecOptions {
	t.Helper()
	return SpecOptions{
		Title:       "Yumme Platform API",
		Version:     "0.4.0-test",
		Description: "Test document",
		ServerURL:   "https://yumme.example.com",
		Services:    services,
		ExtraRoutes: extras,
	}
}

// mustBuild runs Build and fails the test on error.
func mustBuild(t *testing.T, opts SpecOptions) (*Document, []byte) {
	t.Helper()
	doc, body, err := Build(opts)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return doc, body
}

// resolveAllRefs marshals the document and asserts every $ref target exists
// in components.schemas.
func resolveAllRefs(t *testing.T, body []byte) {
	t.Helper()
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("unmarshal document: %v", err)
	}
	components, ok := raw["components"].(map[string]any)
	if !ok {
		t.Fatal("missing components")
	}
	schemas, ok := components["schemas"].(map[string]any)
	if !ok || len(schemas) == 0 {
		t.Fatal("missing or empty components.schemas")
	}
	var walk func(node any, path string)
	walk = func(node any, path string) {
		switch v := node.(type) {
		case map[string]any:
			if ref, ok := v["$ref"].(string); ok {
				const prefix = "#/components/schemas/"
				if !strings.HasPrefix(ref, prefix) {
					t.Errorf("ref %q at %s does not point into components.schemas", ref, path)
					return
				}
				if _, ok := schemas[strings.TrimPrefix(ref, prefix)]; !ok {
					t.Errorf("dangling $ref %q at %s", ref, path)
				}
			}
			for k, child := range v {
				walk(child, path+"/"+k)
			}
		case []any:
			for i, child := range v {
				walk(child, fmt.Sprintf("%s/%d", path, i))
			}
		}
	}
	walk(raw, "$")
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// TestBuildExcludesWorkerGatewayAndIncludesNewServices builds across ALL
// platform.v1 descriptors with WorkerGateway deliberately included in the
// allowlist and asserts it never leaks into paths or tags.
func TestBuildExcludesWorkerGatewayAndIncludesNewServices(t *testing.T) {
	services := platformServices(t) // includes platform.v1.WorkerGateway
	doc, body := mustBuild(t, testOptions(t, services))
	resolveAllRefs(t, body)

	for path := range doc.Paths {
		if strings.Contains(path, "WorkerGateway") {
			t.Errorf("WorkerGateway leaked into paths: %s", path)
		}
	}
	for _, tag := range doc.Tags {
		if strings.Contains(tag.Name, "WorkerGateway") {
			t.Errorf("WorkerGateway leaked into tags: %s", tag.Name)
		}
	}

	// The three new v0.4.0 services must be present with every unary
	// method documented.
	newServices := []string{
		"platform.v1.NotificationService",
		"platform.v1.StorageTargetService",
		"platform.v1.SharedVariableService",
	}
	for _, name := range newServices {
		found := false
		for _, tag := range doc.Tags {
			if tag.Name == name {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s missing from tags", name)
		}
	}
	for _, sd := range services {
		full := string(sd.FullName())
		if strings.Contains(full, "WorkerGateway") {
			continue
		}
		unary := 0
		for i := 0; i < sd.Methods().Len(); i++ {
			md := sd.Methods().Get(i)
			if !md.IsStreamingClient() && !md.IsStreamingServer() {
				unary++
			}
		}
		got := 0
		prefix := "/" + full + "/"
		for path := range doc.Paths {
			if strings.HasPrefix(path, prefix) {
				got++
			}
		}
		if got != unary {
			t.Errorf("%s: got %d documented operations, want %d", full, got, unary)
		}
	}
}

// TestDocumentStructure validates the wire structure of the document: version,
// non-empty paths/schemas, per-operation shapes and the shared Connect error
// schema.
func TestDocumentStructure(t *testing.T) {
	doc, body := mustBuild(t, testOptions(t, platformServices(t)))
	resolveAllRefs(t, body)

	if doc.OpenAPI != "3.1.0" {
		t.Errorf("openapi = %q, want 3.1.0", doc.OpenAPI)
	}
	if len(doc.Paths) == 0 {
		t.Fatal("paths is empty")
	}
	if len(doc.Components.Schemas) == 0 {
		t.Fatal("components.schemas is empty")
	}
	if doc.Info.Title != "Yumme Platform API" || doc.Info.Version != "0.4.0-test" {
		t.Errorf("info = %+v", doc.Info)
	}
	if len(doc.Servers) != 1 || doc.Servers[0].URL != "https://yumme.example.com" {
		t.Errorf("servers = %+v", doc.Servers)
	}

	securitySchemes := doc.Components.SecuritySchemes
	if _, ok := securitySchemes[SecuritySchemeBearer]; !ok {
		t.Error("missing bearerAuth security scheme")
	}
	if _, ok := securitySchemes[SecuritySchemeSessionCookie]; !ok {
		t.Error("missing sessionCookie security scheme")
	}
	errSchema, ok := doc.Components.Schemas[connectErrorSchemaName]
	if !ok {
		t.Fatal("missing connect.error schema")
	}
	codeProp, ok := errSchema.Properties["code"]
	if !ok || codeProp.Type != "string" || len(codeProp.Enum) == 0 {
		t.Errorf("connect.error.code schema invalid: %+v", codeProp)
	}

	for path, item := range doc.Paths {
		// Connect operations are always POST.
		if strings.HasPrefix(path, "/platform.v1.") {
			op := item.Post
			if op == nil {
				t.Errorf("%s: missing POST operation", path)
				continue
			}
			if op.OperationID == "" || len(op.Tags) != 1 {
				t.Errorf("%s: operationId/tags incomplete: %+v", path, op)
			}
			if op.RequestBody == nil {
				t.Errorf("%s: missing requestBody", path)
			} else if media, ok := op.RequestBody.Content["application/json"]; !ok || media.Schema == nil || media.Schema.Ref == "" {
				t.Errorf("%s: requestBody must $ref an input schema", path)
			}
			resp, ok := op.Responses["200"]
			if !ok {
				t.Errorf("%s: missing 200 response", path)
			} else if media, ok := resp.Content["application/json"]; !ok || media.Schema == nil || media.Schema.Ref == "" {
				t.Errorf("%s: 200 response must $ref an output schema", path)
			}
			def, ok := op.Responses["default"]
			if !ok {
				t.Errorf("%s: missing default error response", path)
			} else if media, ok := def.Content["application/json"]; !ok || media.Schema == nil ||
				media.Schema.Ref != "#/components/schemas/"+connectErrorSchemaName {
				t.Errorf("%s: default response must $ref connect.error", path)
			}
			if len(op.Security) != 2 {
				t.Errorf("%s: expected bearer+cookie security, got %+v", path, op.Security)
			}
		}
	}
}

// TestInt64MapsToProtoJSONString verifies the ProtoJSON convention: 64-bit
// integers serialize as strings.
func TestInt64MapsToProtoJSONString(t *testing.T) {
	doc, body := mustBuild(t, testOptions(t, platformServices(t)))
	resolveAllRefs(t, body)

	cfg, ok := doc.Components.Schemas["platform.v1.RuntimeConfig"]
	if !ok {
		t.Fatal("platform.v1.RuntimeConfig schema missing")
	}
	rev, ok := cfg.Properties["revision"]
	if !ok {
		t.Fatal("platform.v1.RuntimeConfig.revision property missing")
	}
	if rev.Type != "string" || rev.Format != "int64" {
		t.Errorf("int64 mapping = %+v, want {type:string, format:int64}", rev)
	}
}

// TestScalarKindMapping covers the complete proto kind → OpenAPI mapping via
// a synthetic descriptor file.
func TestScalarKindMapping(t *testing.T) {
	fd := testRecursiveFile(t)
	svc := fd.Services().Get(0)
	doc, body := mustBuild(t, testOptions(t, []protoreflect.ServiceDescriptor{svc}))
	resolveAllRefs(t, body)

	sc, ok := doc.Components.Schemas["test.Scalars"]
	if !ok {
		t.Fatal("test.Scalars schema missing")
	}
	want := map[string]schemaDoc{
		"i64":  {Type: "string", Format: "int64"},
		"u64":  {Type: "string", Format: "uint64"},
		"s64":  {Type: "string", Format: "int64"},
		"f64":  {Type: "string", Format: "uint64"},
		"s32":  {Type: "integer", Format: "int32"},
		"sf32": {Type: "integer", Format: "int32"},
		"u32":  {Type: "integer"},
		"f32":  {Type: "integer"},
		"fl":   {Type: "number", Format: "float"},
		"db":   {Type: "number", Format: "double"},
		"by":   {Type: "string", Format: "byte"},
		"b":    {Type: "boolean"},
		"s":    {Type: "string"},
	}
	for name, expected := range want {
		got, ok := sc.Properties[name]
		if !ok {
			t.Errorf("property %q missing", name)
			continue
		}
		if got.Type != expected.Type || got.Format != expected.Format {
			t.Errorf("property %q = {%s %s}, want {%s %s}", name, got.Type, got.Format, expected.Type, expected.Format)
		}
	}
}

// TestCycleSafetyAndCompositeMapping verifies recursion, nested messages,
// maps, enums, oneofs and explicit optional presence against the synthetic
// self-referential Node message.
func TestCycleSafetyAndCompositeMapping(t *testing.T) {
	fd := testRecursiveFile(t)
	svc := fd.Services().Get(0)
	doc, body := mustBuild(t, testOptions(t, []protoreflect.ServiceDescriptor{svc}))
	resolveAllRefs(t, body)

	node, ok := doc.Components.Schemas["test.Node"]
	if !ok {
		t.Fatal("test.Node schema missing (cycle broke registration)")
	}

	// repeated Node children → array of $ref back into test.Node.
	children := node.Properties["children"]
	if children == nil || children.Type != "array" || children.Items == nil ||
		children.Items.Ref != "#/components/schemas/test.Node" {
		t.Errorf("children schema = %+v", children)
	}
	// proto3 optional message field → $ref (no x-optional on message fields).
	parent := node.Properties["parent"]
	if parent == nil || parent.Ref != "#/components/schemas/test.Node" || parent.XOptional {
		t.Errorf("parent schema = %+v", parent)
	}
	// proto3 optional scalar → x-optional marker.
	nickname := node.Properties["nickname"]
	if nickname == nil || nickname.Type != "string" || !nickname.XOptional {
		t.Errorf("nickname schema = %+v, want string with x-optional", nickname)
	}
	// map<string, Node> → object with additionalProperties $ref.
	index := node.Properties["index"]
	if index == nil || index.Type != "object" || index.AdditionalProperties == nil ||
		index.AdditionalProperties.Ref != "#/components/schemas/test.Node" {
		t.Errorf("index schema = %+v", index)
	}
	// enum field → $ref to registered enum schema with declaration order.
	kind, ok := doc.Components.Schemas["test.Kind"]
	if !ok {
		t.Fatal("test.Kind enum schema missing")
	}
	if kind.Type != "string" || len(kind.Enum) != 3 ||
		kind.Enum[0] != "KIND_UNSPECIFIED" || kind.Enum[2] != "KIND_B" {
		t.Errorf("test.Kind schema = %+v", kind)
	}
	if node.Properties["kind"] == nil || node.Properties["kind"].Ref != "#/components/schemas/test.Kind" {
		t.Errorf("kind schema = %+v", node.Properties["kind"])
	}
	// nested message registered under its full name.
	if _, ok := doc.Components.Schemas["test.Node.Child"]; !ok {
		t.Error("nested message test.Node.Child not registered")
	}
	// real oneof → x-oneofs metadata listing member fields.
	oneof, ok := doc.Components.Schemas["test.OneofMsg"]
	if !ok {
		t.Fatal("test.OneofMsg schema missing")
	}
	if len(oneof.XOneofs) != 1 || oneof.XOneofs[0].Name != "choice" ||
		len(oneof.XOneofs[0].Fields) != 2 || oneof.XOneofs[0].Fields[0] != "a" || oneof.XOneofs[0].Fields[1] != "b" {
		t.Errorf("x-oneofs = %+v", oneof.XOneofs)
	}
	if oneof.Properties["a"].XOptional {
		t.Error("real oneof member must not carry x-optional")
	}
}

// TestExtraRoutesRendered verifies non-Connect routes, their parameters,
// security, tags and default method.
func TestExtraRoutesRendered(t *testing.T) {
	opts := testOptions(t, platformServices(t),
		ExtraRoute{
			Method:      "GET",
			Path:        "/ws/workspaces/{ws}/apps/{app}/tunnel",
			Summary:     "Secure tunnel WebSocket upgrade",
			Description: "Upgrades to a session-encrypted tunnel stream.",
			Tag:         "tunnel",
			Parameters: []Parameter{
				{Name: "ws", In: "path", Description: "Workspace slug"},
				{Name: "app", In: "path", Description: "Application slug"},
				{Name: "verbose", In: "query"},
			},
			Security: []string{SecuritySchemeSessionCookie, SecuritySchemeBearer},
		},
		ExtraRoute{
			Path:                "/api/openapi.json",
			Tag:                 "meta",
			ResponseDescription: "OpenAPI 3.1.0 document",
		},
	)
	doc, body := mustBuild(t, opts)
	resolveAllRefs(t, body)

	tunnel, ok := doc.Paths["/ws/workspaces/{ws}/apps/{app}/tunnel"]
	if !ok || tunnel.Get == nil {
		t.Fatalf("tunnel route missing: %+v", tunnel)
	}
	if tunnel.Get.Summary != "Secure tunnel WebSocket upgrade" || tunnel.Get.Tags[0] != "tunnel" {
		t.Errorf("tunnel operation = %+v", tunnel.Get)
	}
	if len(tunnel.Get.Parameters) != 3 {
		t.Fatalf("tunnel parameters = %+v", tunnel.Get.Parameters)
	}
	for _, p := range tunnel.Get.Parameters {
		if p.Name == "verbose" {
			if p.Required {
				t.Error("query parameter must not be required")
			}
			continue
		}
		if p.In != "path" || !p.Required {
			t.Errorf("path parameter %s = %+v", p.Name, p)
		}
	}
	if len(tunnel.Get.Security) != 2 {
		t.Errorf("tunnel security = %+v", tunnel.Get.Security)
	}
	if tunnel.Get.RequestBody != nil {
		t.Error("WS upgrade must not have requestBody")
	}

	meta, ok := doc.Paths["/api/openapi.json"]
	if !ok || meta.Get == nil {
		t.Fatalf("meta route missing: %+v", meta)
	}
	if desc := meta.Get.Responses["200"].Description; desc != "OpenAPI 3.1.0 document" {
		t.Errorf("meta 200 description = %q", desc)
	}
	if meta.Get.Security != nil {
		t.Errorf("meta security = %+v, want nil", meta.Get.Security)
	}

	tagNames := map[string]bool{}
	for _, tag := range doc.Tags {
		tagNames[tag.Name] = true
	}
	if !tagNames["tunnel"] || !tagNames["meta"] {
		t.Errorf("extra route tags missing from tags list: %+v", doc.Tags)
	}
}

// TestExcludedServicesOption verifies the additional exclusion list.
func TestExcludedServicesOption(t *testing.T) {
	opts := testOptions(t, platformServices(t))
	opts.ExcludedServices = []string{"platform.v1.AuditService"}
	doc, body := mustBuild(t, opts)
	resolveAllRefs(t, body)

	for _, tag := range doc.Tags {
		if tag.Name == "platform.v1.AuditService" {
			t.Error("excluded service leaked into tags")
		}
	}
	for path := range doc.Paths {
		if strings.HasPrefix(path, "/platform.v1.AuditService/") {
			t.Errorf("excluded service leaked into paths: %s", path)
		}
	}
}

// TestDeterminism verifies byte-identical JSON and identical ETags across
// repeated builds.
func TestDeterminism(t *testing.T) {
	services := platformServices(t)
	opts := testOptions(t, services,
		ExtraRoute{Path: "/api/openapi.json", Tag: "meta"},
		ExtraRoute{Method: "GET", Path: "/ws/workspaces/{ws}/apps/{app}/tunnel", Tag: "tunnel",
			Parameters: []Parameter{{Name: "ws", In: "path"}, {Name: "app", In: "path"}}},
	)
	_, body1 := mustBuild(t, opts)
	_, body2 := mustBuild(t, opts)
	if !bytes.Equal(body1, body2) {
		t.Fatal("two Build calls produced different JSON bytes")
	}

	h1, err := Handler(opts)
	if err != nil {
		t.Fatalf("Handler: %v", err)
	}
	h2, err := Handler(opts)
	if err != nil {
		t.Fatalf("Handler: %v", err)
	}
	etag := func(h http.Handler) string {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/openapi.json", nil))
		return rec.Header().Get("ETag")
	}
	if e1, e2 := etag(h1), etag(h2); e1 == "" || e1 != e2 {
		t.Fatalf("ETags differ or empty: %q vs %q", e1, e2)
	}
}

// TestHandlerBehavior covers 200/304/405/HEAD and response headers.
func TestHandlerBehavior(t *testing.T) {
	opts := testOptions(t, platformServices(t))
	_, body := mustBuild(t, opts)
	h, err := Handler(opts)
	if err != nil {
		t.Fatalf("Handler: %v", err)
	}

	// Plain GET.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/openapi.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=300" {
		t.Errorf("Cache-Control = %q", cc)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" || !strings.HasPrefix(etag, `"`) || !strings.HasSuffix(etag, `"`) {
		t.Fatalf("ETag = %q, want a quoted strong validator", etag)
	}
	if !bytes.Equal(rec.Body.Bytes(), body) {
		t.Error("served body differs from Build output")
	}

	// Conditional GET → 304.
	for _, inm := range []string{etag, "W/" + etag, "*"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/openapi.json", nil)
		req.Header.Set("If-None-Match", inm)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified {
			t.Errorf("If-None-Match %q: status = %d, want 304", inm, rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("If-None-Match %q: 304 carried a body", inm)
		}
	}

	// Non-matching validator → full 200.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/openapi.json", nil)
	req.Header.Set("If-None-Match", `"stale-value"`)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("stale If-None-Match: status = %d, want 200", rec.Code)
	}

	// HEAD → 200 with headers but no body.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/api/openapi.json", nil))
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Errorf("HEAD: status = %d, body len = %d", rec.Code, rec.Body.Len())
	}

	// POST → 405 with Allow header.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/openapi.json", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", rec.Code)
	}
	if allow := rec.Header().Get("Allow"); allow != "GET, HEAD" {
		t.Errorf("Allow = %q", allow)
	}
}

// TestDuplicateExtraRouteCollision rejects conflicting operations for the
// same method and path.
func TestDuplicateExtraRouteCollision(t *testing.T) {
	opts := testOptions(t, nil,
		ExtraRoute{Path: "/dup", Tag: "x"},
		ExtraRoute{Path: "/dup", Tag: "y"},
	)
	if _, _, err := Build(opts); err == nil {
		t.Fatal("expected duplicate route error, got nil")
	}
}

// TestEmptyAllowlistProducesValidDocument ensures an empty service list still
// yields a structurally valid document.
func TestEmptyAllowlistProducesValidDocument(t *testing.T) {
	doc, body := mustBuild(t, SpecOptions{Title: "Empty", Version: "0.0.0"})
	resolveAllRefs(t, body)
	if doc.OpenAPI != "3.1.0" || len(doc.Paths) != 0 || len(doc.Tags) != 0 {
		t.Errorf("empty document = %+v", doc)
	}
	if _, ok := doc.Components.Schemas[connectErrorSchemaName]; !ok {
		t.Error("connect.error schema missing in empty document")
	}
}

// TestMethodSecurityAnonymousAndOptional verifies that empty MethodSecurity
// slices emit explicit "security": [] and SecuritySchemeAnonymous emits {}
// alongside named schemes for optional authentication.
func TestMethodSecurityAnonymousAndOptional(t *testing.T) {
	opts := testOptions(t, platformServices(t),
		ExtraRoute{
			Method:   "GET",
			Path:     "/optional-extra",
			Tag:      "extra",
			Security: []string{SecuritySchemeAnonymous, SecuritySchemeBearer},
		},
	)
	opts.MethodSecurity = map[string][]string{
		"/platform.v1.OAuthAdminService/ListPublicOIDCProviders": {},
		"/platform.v1.IdentityService/GetSession":                {SecuritySchemeAnonymous, SecuritySchemeBearer, SecuritySchemeSessionCookie},
	}
	_, body := mustBuild(t, opts)
	resolveAllRefs(t, body)

	var raw struct {
		Paths map[string]map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("unmarshal raw document: %v", err)
	}
	if got := string(raw.Paths["/platform.v1.OAuthAdminService/ListPublicOIDCProviders"]["post"]["security"]); got != "[]" {
		t.Errorf("ListPublicOIDCProviders security = %q, want []", got)
	}
	if got := string(raw.Paths["/platform.v1.IdentityService/GetSession"]["post"]["security"]); got != `[{},{"bearerAuth":[]},{"sessionCookie":[]}]` {
		t.Errorf("GetSession security = %q, want [{},{\"bearerAuth\":[]},{\"sessionCookie\":[]}]", got)
	}
	if got := string(raw.Paths["/optional-extra"]["get"]["security"]); got != `[{},{"bearerAuth":[]}]` {
		t.Errorf("/optional-extra security = %q, want [{},{\"bearerAuth\":[]}]", got)
	}
}

func TestGetDeploymentHookLogsOpenAPIContract(t *testing.T) {
	opts := testOptions(t, platformServices(t))
	opts.ConnectPathPrefix = "/api"
	_, body := mustBuild(t, opts)
	resolveAllRefs(t, body)

	var doc struct {
		Paths      map[string]map[string]map[string]json.RawMessage `json:"paths"`
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Type string `json:"type"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("unmarshal OpenAPI doc: %v", err)
	}
	const route = "/api/platform.v1.DeploymentService/GetDeploymentHookLogs"
	op := doc.Paths[route]["post"]
	if op == nil {
		t.Fatalf("missing OpenAPI path %s", route)
	}
	// Strictly require bearerAuth or sessionCookie only (anonymous {} object forbidden).
	if sec := string(op["security"]); sec != `[{"bearerAuth":[]},{"sessionCookie":[]}]` {
		t.Errorf("GetDeploymentHookLogs security = %q, want [{\"bearerAuth\":[]},{\"sessionCookie\":[]}]", sec)
	}
	// Verify exact request/response schema $ref targets.
	var reqBody struct {
		Content map[string]struct {
			Schema struct {
				Ref string `json:"$ref"`
			} `json:"schema"`
		} `json:"content"`
	}
	if err := json.Unmarshal(op["requestBody"], &reqBody); err != nil {
		t.Fatalf("unmarshal requestBody: %v", err)
	}
	if got := reqBody.Content["application/json"].Schema.Ref; got != "#/components/schemas/platform.v1.GetDeploymentHookLogsRequest" {
		t.Errorf("request schema ref = %q", got)
	}
	var responses map[string]struct {
		Content map[string]struct {
			Schema struct {
				Ref string `json:"$ref"`
			} `json:"schema"`
		} `json:"content"`
	}
	if err := json.Unmarshal(op["responses"], &responses); err != nil {
		t.Fatalf("unmarshal responses: %v", err)
	}
	if got := responses["200"].Content["application/json"].Schema.Ref; got != "#/components/schemas/platform.v1.GetDeploymentHookLogsResponse" {
		t.Errorf("response 200 schema ref = %q", got)
	}
	assertTypes := func(schemaName string, want map[string]string) {
		t.Helper()
		schema, ok := doc.Components.Schemas[schemaName]
		if !ok {
			t.Fatalf("missing schema %s", schemaName)
		}
		for field, wantType := range want {
			prop, ok := schema.Properties[field]
			if !ok {
				t.Errorf("%s missing property %q", schemaName, field)
				continue
			}
			if prop.Type != wantType {
				t.Errorf("%s.%s type = %q, want %q", schemaName, field, prop.Type, wantType)
			}
		}
	}
	assertTypes("platform.v1.GetDeploymentHookLogsRequest", map[string]string{
		"workspaceId":   "string",
		"applicationId": "string",
		"operationId":   "string",
		"tailLines":     "integer",
		"sinceSeconds":  "string",
	})
	assertTypes("platform.v1.DeploymentOperation", map[string]string{
		"hookState":   "string",
		"hookJobUid":  "string",
		"hookJobName": "string",
	})
	assertTypes("platform.v1.GetDeploymentHookLogsResponse", map[string]string{
		"content":           "string",
		"truncated":         "boolean",
		"jobName":           "string",
		"jobUid":            "string",
		"podName":           "string",
		"podUid":            "string",
		"container":         "string",
		"available":         "boolean",
		"unavailableReason": "string",
	})
	assertTypes("platform.v1.Cluster", map[string]string{
		"hasActiveCertificate":    "boolean",
		"hasUnrevokedCertificate": "boolean",
		"certificateExpired":      "boolean",
		"certificateNotYetValid":  "boolean",
	})
}

func TestSystemComponentOpenAPISchema(t *testing.T) {
	doc, body := mustBuild(t, testOptions(t, platformServices(t)))
	resolveAllRefs(t, body)

	schema, ok := doc.Components.Schemas["platform.v1.SystemComponent"]
	if !ok {
		t.Fatal("missing platform.v1.SystemComponent schema")
	}
	want := map[string]struct {
		typ      string
		format   string
		optional bool
	}{
		"workloadKind":          {typ: "string"},
		"workloadName":          {typ: "string"},
		"readyReplicas":         {typ: "integer", format: "int32", optional: true},
		"desiredReplicas":       {typ: "integer", format: "int32", optional: true},
		"cpuUsageMilli":         {typ: "string", format: "int64", optional: true},
		"memoryWorkingSetBytes": {typ: "string", format: "int64", optional: true},
		"networkRxBytesPerSec":  {typ: "string", format: "int64", optional: true},
		"networkTxBytesPerSec":  {typ: "string", format: "int64", optional: true},
		"diskReadBytesPerSec":   {typ: "string", format: "int64", optional: true},
		"diskWriteBytesPerSec":  {typ: "string", format: "int64", optional: true},
		"metricsCollectedAt":    {typ: "string"},
	}
	for field, expected := range want {
		prop, ok := schema.Properties[field]
		if !ok {
			t.Errorf("platform.v1.SystemComponent missing property %q", field)
			continue
		}
		if prop.Type != expected.typ || prop.Format != expected.format || prop.XOptional != expected.optional {
			t.Errorf("platform.v1.SystemComponent.%s = {type:%q format:%q x-optional:%v}, want {type:%q format:%q x-optional:%v}",
				field, prop.Type, prop.Format, prop.XOptional, expected.typ, expected.format, expected.optional)
		}
	}
}
