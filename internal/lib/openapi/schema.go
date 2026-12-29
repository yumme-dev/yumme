package openapi

import (
	"sort"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// schemaDoc is a JSON Schema node used throughout the document. Exactly one
// of Ref / typed shape is populated per node. Ref-only nodes point into
// components.schemas; sibling keywords are never emitted next to $ref.
type schemaDoc struct {
	Type                 string                `json:"type,omitempty"`
	Format               string                `json:"format,omitempty"`
	Enum                 []string              `json:"enum,omitempty"`
	Items                *schemaDoc            `json:"items,omitempty"`
	Properties           map[string]*schemaDoc `json:"properties,omitempty"`
	AdditionalProperties *schemaDoc            `json:"additionalProperties,omitempty"`
	Ref                  string                `json:"$ref,omitempty"`
	// XOptional marks proto3 fields with explicit presence (`optional`
	// keyword on scalar/enum/string/bytes fields). Repeated fields and
	// message fields never carry it.
	XOptional bool `json:"x-optional,omitempty"`
	// XOneofs notes real (non-synthetic) proto oneof groups of the
	// containing message: at most one member field is set per message.
	XOneofs []oneofDoc `json:"x-oneofs,omitempty"`
	// XRequired lists proto2-style required fields (sorted JSON names);
	// always empty for proto3 messages.
	XRequired []string `json:"x-required,omitempty"`
}

// oneofDoc names one real oneof group and its member fields (sorted JSON
// names).
type oneofDoc struct {
	Name   string   `json:"name"`
	Fields []string `json:"fields"`
}

// schemaRef returns a $ref-only node for a registered schema key.
func schemaRef(key string) *schemaDoc {
	return &schemaDoc{Ref: "#/components/schemas/" + key}
}

// schemaRegistry deduplicates message and enum schemas into
// components.schemas keyed by their full proto names and keeps recursion
// cycle-safe: a message currently being built is marked in progress and any
// reference back into it becomes a deferred $ref that resolves once the
// build completes.
type schemaRegistry struct {
	schemas    map[string]*schemaDoc
	inProgress map[string]bool
}

func newSchemaRegistry() *schemaRegistry {
	return &schemaRegistry{
		schemas:    make(map[string]*schemaDoc),
		inProgress: make(map[string]bool),
	}
}

// messageSchema registers (or references) a message schema and returns a
// $ref node pointing at it. Well-known time types are returned inline and
// never registered.
func (r *schemaRegistry) messageSchema(md protoreflect.MessageDescriptor) *schemaDoc {
	name := string(md.FullName())
	switch name {
	case "google.protobuf.Timestamp":
		// ProtoJSON: RFC 3339 string, e.g. "2026-01-02T15:04:05Z".
		return &schemaDoc{Type: "string", Format: "date-time"}
	case "google.protobuf.Duration":
		// ProtoJSON: decimal seconds with "s" suffix, e.g. "3.5s".
		return &schemaDoc{Type: "string"}
	}
	if _, ok := r.schemas[name]; ok {
		return schemaRef(name)
	}
	if r.inProgress[name] {
		// Cycle: emit the deferred reference; the target schema will be
		// registered when its own build completes.
		return schemaRef(name)
	}
	r.inProgress[name] = true
	s := r.buildMessage(name, md)
	delete(r.inProgress, name)
	r.schemas[name] = s
	return schemaRef(name)
}

// buildMessage materializes the object schema for one message.
func (r *schemaRegistry) buildMessage(name string, md protoreflect.MessageDescriptor) *schemaDoc {
	s := &schemaDoc{Type: "object"}
	props := make(map[string]*schemaDoc, md.Fields().Len())

	oneofMembers := make(map[protoreflect.Name][]string)
	for i := 0; i < md.Fields().Len(); i++ {
		f := md.Fields().Get(i)
		jsonName := f.JSONName()
		props[jsonName] = r.fieldSchema(f)
		od := f.ContainingOneof()
		realOneof := od != nil && !od.IsSynthetic()
		if f.HasPresence() && !f.IsList() && !f.IsMap() && f.Message() == nil && !realOneof {
			// Explicit presence on scalar/enum/string/bytes fields
			// (proto3 `optional`); members of a real oneof are already
			// covered by the x-oneofs metadata.
			props[jsonName].XOptional = true
		}
		if realOneof {
			oneofMembers[od.Name()] = append(oneofMembers[od.Name()], jsonName)
		}
	}
	s.Properties = props

	if len(oneofMembers) > 0 {
		oneofs := make([]oneofDoc, 0, len(oneofMembers))
		for name, fields := range oneofMembers {
			sort.Strings(fields)
			oneofs = append(oneofs, oneofDoc{Name: string(name), Fields: fields})
		}
		sort.Slice(oneofs, func(i, j int) bool { return oneofs[i].Name < oneofs[j].Name })
		s.XOneofs = oneofs
	}

	// Proto2-style required fields (unused in proto3, mapped for
	// completeness); sorted for determinism.
	var required []string
	for i := 0; i < md.Fields().Len(); i++ {
		f := md.Fields().Get(i)
		if f.Cardinality() == protoreflect.Required {
			required = append(required, f.JSONName())
		}
	}
	if len(required) > 0 {
		sort.Strings(required)
		s.XRequired = required
	}
	return s
}

// fieldSchema maps one field descriptor to its JSON Schema node following the
// ProtoJSON mapping.
func (r *schemaRegistry) fieldSchema(f protoreflect.FieldDescriptor) *schemaDoc {
	if f.IsMap() {
		// ProtoJSON map keys are always strings; the value schema follows
		// the value field type.
		return &schemaDoc{
			Type:                 "object",
			AdditionalProperties: r.fieldValueSchema(f.MapValue()),
		}
	}
	if f.IsList() {
		return &schemaDoc{
			Type:  "array",
			Items: r.fieldValueSchema(f),
		}
	}
	return r.fieldValueSchema(f)
}

// fieldValueSchema maps a scalar/enum/message field (or map value) descriptor
// to its JSON Schema node.
func (r *schemaRegistry) fieldValueSchema(f protoreflect.FieldDescriptor) *schemaDoc {
	switch f.Kind() {
	case protoreflect.BoolKind:
		return &schemaDoc{Type: "boolean"}
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return &schemaDoc{Type: "integer", Format: "int32"}
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		// ProtoJSON: 64-bit integers serialize as decimal strings.
		return &schemaDoc{Type: "string", Format: "int64"}
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return &schemaDoc{Type: "integer"}
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		// ProtoJSON: 64-bit integers serialize as decimal strings.
		return &schemaDoc{Type: "string", Format: "uint64"}
	case protoreflect.FloatKind:
		return &schemaDoc{Type: "number", Format: "float"}
	case protoreflect.DoubleKind:
		return &schemaDoc{Type: "number", Format: "double"}
	case protoreflect.StringKind:
		return &schemaDoc{Type: "string"}
	case protoreflect.BytesKind:
		// ProtoJSON: base64-encoded string.
		return &schemaDoc{Type: "string", Format: "byte"}
	case protoreflect.EnumKind:
		return r.enumSchema(f.Enum())
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return r.messageSchema(f.Message())
	default:
		return &schemaDoc{Type: "string"}
	}
}

// enumSchema registers (or references) an enum schema keyed by its full proto
// name; enum values keep declaration order (deterministic, meaningful).
func (r *schemaRegistry) enumSchema(ed protoreflect.EnumDescriptor) *schemaDoc {
	name := string(ed.FullName())
	if _, ok := r.schemas[name]; ok {
		return schemaRef(name)
	}
	if r.inProgress[name] {
		return schemaRef(name)
	}
	r.inProgress[name] = true
	values := make([]string, 0, ed.Values().Len())
	for i := 0; i < ed.Values().Len(); i++ {
		values = append(values, string(ed.Values().Get(i).Name()))
	}
	delete(r.inProgress, name)
	r.schemas[name] = &schemaDoc{Type: "string", Enum: values}
	return schemaRef(name)
}
