package codegen

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"

	"github.com/t4wefan/meshcall/meshcall-router/internal/contract"
)

// The ArkTS target: the client model (clientmodel.go) spelled for the
// meshcall-arkts HarmonyOS runtime. One file: strict-ArkTS-compliant models
// (zero any/unknown, zero reflection, zero object spread, zero #private,
// zero Ajv/eval) with explicit JsonCodec helpers and an async client.

func init() {
	registerTarget(Target{
		Language: "arkts", Extension: ".ets", Golden: "client.ets",
		FileName: func(service *contract.Service, opts TargetOptions) string {
			if opts.ClassName != "" {
				return opts.ClassName + ".ets"
			}
			return ArkTSClientName(service) + ".ets"
		},
		Render: func(service *contract.Service, opts TargetOptions) string {
			return RenderArkTSClient(service, ArkTSOptions{ClassName: opts.ClassName, RuntimeImport: opts.RuntimeImport})
		},
	})
}

// ArkTSOptions configures the ArkTS client generator.
type ArkTSOptions struct {
	// ClassName is the client class (default: the service's last name
	// segment plus "Client").
	ClassName string
	// RuntimeImport is the ArkTS HAR package or module path (default "meshcall").
	RuntimeImport string
}

func (o ArkTSOptions) withDefaults(service *contract.Service) ArkTSOptions {
	if o.RuntimeImport == "" {
		o.RuntimeImport = "meshcall"
	}
	if o.ClassName == "" {
		o.ClassName = ArkTSClientName(service)
	}
	return o
}

// ArkTSClientName is the default client class: "demo.v1.Greeting" → "GreetingClient".
func ArkTSClientName(service *contract.Service) string {
	return arktsTypeName(serviceBaseName(service.Name), "Service") + "Client"
}

func arktsTypeName(value, fallback string) string {
	return camelCase(value, fallback, true, nil)
}

func arktsMemberName(value, fallback string) string {
	return camelCase(value, fallback, false, nil)
}

var arktsNaming = Naming{
	TypeName: arktsTypeName, MemberName: arktsMemberName,
	// Names a generated method may not take as parameters: the ones it adds.
	ReservedParams: map[string]bool{
		"options": true, "instance": true, "items": true, "rpc": true,
	},
	// Built-in ArkTS/JS types and runtime types imported by the generated file.
	ReservedTypes: map[string]bool{
		"Array": true, "ArrayBuffer": true, "BigInt": true, "Boolean": true, "Date": true,
		"Error": true, "Function": true, "Map": true, "Number": true, "Object": true,
		"Promise": true, "Record": true, "RegExp": true, "Set": true, "String": true,
		"Symbol": true, "Uint8Array": true, "Void": true,
		"any": true, "bigint": true, "boolean": true, "never": true, "null": true,
		"number": true, "object": true, "string": true, "symbol": true, "undefined": true,
		"unknown": true, "void": true,
		"CallOptions": true, "ClientInputSource": true, "DuplexCall": true,
		"DuplexCallOptions": true, "JsonCodec": true, "JsonCodecs": true,
		"JsonObject": true, "JsonValue": true, "Mesh": true, "MeshCallError": true,
		"MeshCallRpc": true, "ServerStream": true,
	},
	// Members declared on generated classes or JS/ArkTS reserved member/keyword names.
	ReservedMembers: map[string]bool{
		"constructor": true, "prototype": true, "toString": true, "valueOf": true,
		"rpc": true, "boundInstance": true, "withOptions": true, "SERVICE_NAME": true,
		"encode": true, "decode": true, "CODEC": true,
		// ArkTS / TypeScript keywords (ArkTS has no backtick identifier escaping).
		"abstract": true, "as": true, "asserts": true, "async": true, "await": true,
		"break": true, "case": true, "catch": true, "class": true, "const": true,
		"continue": true, "debugger": true, "declare": true, "default": true, "delete": true,
		"do": true, "else": true, "enum": true, "export": true, "extends": true,
		"false": true, "finally": true, "for": true, "function": true, "if": true,
		"implements": true, "import": true, "in": true, "instanceof": true, "interface": true,
		"let": true, "new": true, "null": true, "package": true, "private": true,
		"protected": true, "public": true, "return": true, "static": true, "struct": true,
		"super": true, "switch": true, "this": true, "throw": true, "true": true,
		"try": true, "type": true, "typeof": true, "undefined": true, "var": true,
		"void": true, "while": true, "with": true, "yield": true,
	},
}

// arktsFlatMap maps nested TypeDecl paths (["Request", "Diff"]) to unique
// top-level ArkTS class names ("RequestDiff") because ArkTS forbids nested
// class declarations inside classes.
type arktsFlatMap struct {
	names map[string]string // joined "." path -> flat top-level ArkTS class name
	taken map[string]bool
	decls []*arktsFlatDecl // top-level declarations in stable emission order
}

type arktsFlatDecl struct {
	decl *TypeDecl
	name string
}

func buildArkTSFlatMap(model *ClientModel) *arktsFlatMap {
	fm := &arktsFlatMap{
		names: map[string]string{},
		taken: map[string]bool{model.ClientName: true},
	}
	for k := range arktsNaming.ReservedTypes {
		fm.taken[k] = true
	}
	// Reserve every top-level type name and companion Values/Codec name first.
	for _, decl := range model.Types {
		fm.names[decl.Name] = decl.Name
		fm.taken[decl.Name] = true
		if decl.Kind == DeclEnum {
			fm.taken[decl.Name+"Values"] = true
			fm.taken[decl.Name+"Codec"] = true
		} else if decl.Kind == DeclAlias {
			fm.taken[decl.Name+"Codec"] = true
		}
	}
	var visit func(parentPath []string, decl *TypeDecl)
	visit = func(parentPath []string, decl *TypeDecl) {
		path := append(append([]string{}, parentPath...), decl.Name)
		key := strings.Join(path, ".")
		flatName, ok := fm.names[key]
		if !ok {
			base := strings.Join(path, "")
			flatName = base
			if fm.taken[flatName] {
				flatName = base + "Value"
				for n := 2; fm.taken[flatName]; n++ {
					flatName = base + "Value" + strconv.Itoa(n)
				}
			}
			fm.names[key] = flatName
			fm.taken[flatName] = true
		}
		// Emit nested types before or right next to their enclosing type so
		// static CODEC initializers always reference already-declared classes.
		for _, nested := range decl.Nested {
			visit(path, nested)
		}
		fm.decls = append(fm.decls, &arktsFlatDecl{decl: decl, name: flatName})
	}
	for _, decl := range model.Types {
		visit(nil, decl)
	}
	return fm
}

func (fm *arktsFlatMap) resolve(path []string) string {
	key := strings.Join(path, ".")
	if name, ok := fm.names[key]; ok {
		return name
	}
	return strings.Join(path, "")
}

func arktsType(e TypeExpr, fm *arktsFlatMap, uses map[string]bool) string {
	switch e.Kind {
	case ExprInt, ExprDouble:
		return "number"
	case ExprString:
		return "string"
	case ExprBool:
		return "boolean"
	case ExprArray:
		return "Array<" + arktsType(*e.Elem, fm, uses) + ">"
	case ExprMap:
		return "Map<string, " + arktsType(*e.Elem, fm, uses) + ">"
	case ExprJSONObject:
		uses["JsonObject"] = true
		return "JsonObject"
	case ExprNamed:
		return fm.resolve(e.Path)
	}
	uses["JsonValue"] = true
	return "JsonValue"
}

func arktsCodecExpr(e TypeExpr, fm *arktsFlatMap, kinds map[string]DeclKind, uses map[string]bool) string {
	uses["JsonCodecs"] = true
	switch e.Kind {
	case ExprInt:
		return "JsonCodecs.int"
	case ExprDouble:
		return "JsonCodecs.double"
	case ExprString:
		return "JsonCodecs.string"
	case ExprBool:
		return "JsonCodecs.bool"
	case ExprArray:
		return "JsonCodecs.array<" + arktsType(*e.Elem, fm, uses) + ">(" + arktsCodecExpr(*e.Elem, fm, kinds, uses) + ")"
	case ExprMap:
		return "JsonCodecs.map<" + arktsType(*e.Elem, fm, uses) + ">(" + arktsCodecExpr(*e.Elem, fm, kinds, uses) + ")"
	case ExprJSONObject:
		return "JsonCodecs.jsonObject"
	case ExprNamed:
		name := fm.resolve(e.Path)
		if k, ok := kinds[name]; ok && (k == DeclEnum || k == DeclAlias) {
			return name + "Codec.CODEC"
		}
		return name + ".CODEC"
	}
	return "JsonCodecs.any"
}

func arktsDoc(text, indent string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	text = strings.ReplaceAll(text, "*/", "*&#47;")
	lines := strings.Split(text, "\n")
	if len(lines) == 1 {
		return indent + "/** " + strings.TrimRight(lines[0], " \t") + " */\n"
	}
	var b strings.Builder
	b.WriteString(indent + "/**\n")
	for _, line := range lines {
		b.WriteString(strings.TrimRight(indent+" * "+line, " \t") + "\n")
	}
	b.WriteString(indent + " */\n")
	return b.String()
}

func arktsString(value string) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func arktsLiteral(value any, kind ExprKind) (string, bool) {
	switch v := value.(type) {
	case bool:
		if kind == ExprBool {
			return strconv.FormatBool(v), true
		}
	case string:
		if kind == ExprString {
			return arktsString(v), true
		}
	case json.Number:
		if kind == ExprInt {
			if _, err := v.Int64(); err == nil {
				return v.String(), true
			}
		}
		if kind == ExprDouble {
			return v.String(), true
		}
	}
	return "", false
}

func arktsStruct(decl *TypeDecl, name string, fm *arktsFlatMap, kinds map[string]DeclKind, uses map[string]bool) string {
	uses["JsonCodec"] = true
	uses["JsonCodecs"] = true
	uses["JsonObject"] = true
	uses["JsonValue"] = true

	var b strings.Builder
	b.WriteString(arktsDoc(decl.Description, ""))
	b.WriteString("export class " + name + " {\n")

	for _, f := range decl.Fields {
		b.WriteString(arktsDoc(f.Description, "  "))
		typ := arktsType(f.Type, fm, uses)
		switch {
		case f.RequiredNull:
			b.WriteString("  public " + f.Name + ": " + typ + " | null;\n")
		case f.Optional:
			b.WriteString("  public " + f.Name + "?: " + typ + ";\n")
		default:
			b.WriteString("  public " + f.Name + ": " + typ + ";\n")
		}
	}

	if len(decl.Fields) > 0 {
		b.WriteString("\n")
	}

	// Constructor: optional fields before a required field use `T | undefined`
	// (no `?`), matching strict TypeScript/ArkTS parameter rules.
	hasRequiredAfter := make([]bool, len(decl.Fields))
	seenReq := false
	for i := len(decl.Fields) - 1; i >= 0; i-- {
		hasRequiredAfter[i] = seenReq
		if !decl.Fields[i].Optional || decl.Fields[i].RequiredNull {
			seenReq = true
		}
	}
	var ctorParams []string
	for i, f := range decl.Fields {
		typ := arktsType(f.Type, fm, uses)
		switch {
		case f.RequiredNull:
			ctorParams = append(ctorParams, f.Name+": "+typ+" | null")
		case f.Optional:
			if hasRequiredAfter[i] {
				ctorParams = append(ctorParams, f.Name+": "+typ+" | undefined")
			} else {
				ctorParams = append(ctorParams, f.Name+"?: "+typ)
			}
		default:
			ctorParams = append(ctorParams, f.Name+": "+typ)
		}
	}
	if len(ctorParams) == 0 {
		b.WriteString("  public constructor() {}\n")
	} else {
		b.WriteString("  public constructor(" + strings.Join(ctorParams, ", ") + ") {\n")
		for _, f := range decl.Fields {
			b.WriteString("    this." + f.Name + " = " + f.Name + ";\n")
		}
		b.WriteString("  }\n")
	}

	// encode
	encodeParam := "value"
	if len(decl.Fields) == 0 {
		encodeParam = "_value"
	}
	b.WriteString("\n  public static encode(" + encodeParam + ": " + name + "): JsonValue {\n")
	b.WriteString("    const obj: JsonObject = new Map<string, JsonValue>();\n")
	for _, f := range decl.Fields {
		codec := arktsCodecExpr(f.Type, fm, kinds, uses)
		keyLit := arktsString(f.Key)
		switch {
		case f.RequiredNull:
			b.WriteString("    obj.set(" + keyLit + ", value." + f.Name + " === null ? JsonValue.nullValue() : " + codec + ".encode(value." + f.Name + "));\n")
		case f.Optional:
			b.WriteString("    if (value." + f.Name + " !== undefined) {\n")
			b.WriteString("      obj.set(" + keyLit + ", " + codec + ".encode(value." + f.Name + "));\n")
			b.WriteString("    }\n")
		default:
			b.WriteString("    obj.set(" + keyLit + ", " + codec + ".encode(value." + f.Name + "));\n")
		}
	}
	b.WriteString("    return JsonValue.fromObject(obj);\n")
	b.WriteString("  }\n")

	// decode
	b.WriteString("\n  public static decode(value: JsonValue, path: string = \"\"): " + name + " {\n")
	if len(decl.Fields) == 0 {
		b.WriteString("    JsonCodecs.decodeObject(value, path);\n")
		b.WriteString("    return new " + name + "();\n")
	} else {
		b.WriteString("    const obj: JsonObject = JsonCodecs.decodeObject(value, path);\n")
		b.WriteString("    return new " + name + "(\n")
		for _, f := range decl.Fields {
			typ := arktsType(f.Type, fm, uses)
			codec := arktsCodecExpr(f.Type, fm, kinds, uses)
			keyLit := arktsString(f.Key)
			switch {
			case f.RequiredNull:
				b.WriteString("      JsonCodecs.decodeRequiredNull<" + typ + ">(obj, " + keyLit + ", path, " + codec + "),\n")
			case f.Optional:
				b.WriteString("      JsonCodecs.decodeOptional<" + typ + ">(obj, " + keyLit + ", path, " + codec + "),\n")
			default:
				b.WriteString("      JsonCodecs.decodeRequired<" + typ + ">(obj, " + keyLit + ", path, " + codec + "),\n")
			}
		}
		b.WriteString("    );\n")
	}
	b.WriteString("  }\n")

	// static CODEC
	b.WriteString("\n  public static readonly CODEC: JsonCodec<" + name + "> = new JsonCodec<" + name + ">(\n")
	b.WriteString("    (value: " + name + "): JsonValue => " + name + ".encode(value),\n")
	b.WriteString("    (value: JsonValue, path: string): " + name + " => " + name + ".decode(value, path),\n")
	b.WriteString("  );\n")
	b.WriteString("}\n")
	return b.String()
}

func arktsDecl(item *arktsFlatDecl, fm *arktsFlatMap, kinds map[string]DeclKind, uses map[string]bool) string {
	decl := item.decl
	name := item.name
	switch decl.Kind {
	case DeclEnum:
		uses["JsonCodec"] = true
		uses["JsonCodecs"] = true
		var b strings.Builder
		b.WriteString(arktsDoc(decl.Description, ""))
		b.WriteString("export type " + name + " = string;\n\n")
		b.WriteString("/** Known values of " + name + "; a newer server may send others. */\n")
		b.WriteString("export class " + name + "Values {\n")
		for _, v := range decl.Enum {
			b.WriteString("  public static readonly " + v.Name + ": " + name + " = " + arktsString(v.Value) + ";\n")
		}
		b.WriteString("}\n\n")
		b.WriteString("export class " + name + "Codec {\n")
		b.WriteString("  public static readonly CODEC: JsonCodec<" + name + "> = JsonCodecs.string;\n")
		b.WriteString("}\n")
		return b.String()
	case DeclAlias:
		uses["JsonCodec"] = true
		uses["JsonCodecs"] = true
		uses["JsonValue"] = true
		base := arktsType(decl.Alias, fm, uses)
		fullType := base
		codecExpr := arktsCodecExpr(decl.Alias, fm, kinds, uses)
		if decl.AliasNullable {
			fullType = base + " | null"
			codecExpr = "JsonCodecs.nullable<" + base + ">(" + codecExpr + ")"
		}
		var b strings.Builder
		b.WriteString(arktsDoc(decl.Description, ""))
		b.WriteString("export type " + name + " = " + fullType + ";\n\n")
		b.WriteString("export class " + name + "Codec {\n")
		b.WriteString("  public static encode(value: " + name + "): JsonValue {\n")
		b.WriteString("    return " + codecExpr + ".encode(value);\n")
		b.WriteString("  }\n\n")
		b.WriteString("  public static decode(value: JsonValue, path: string = \"\"): " + name + " {\n")
		b.WriteString("    return " + codecExpr + ".decode(value, path);\n")
		b.WriteString("  }\n\n")
		b.WriteString("  public static readonly CODEC: JsonCodec<" + name + "> = new JsonCodec<" + name + ">(\n")
		b.WriteString("    (value: " + name + "): JsonValue => " + name + "Codec.encode(value),\n")
		b.WriteString("    (value: JsonValue, path: string): " + name + " => " + name + "Codec.decode(value, path),\n")
		b.WriteString("  );\n")
		b.WriteString("}\n")
		return b.String()
	}
	return arktsStruct(decl, name, fm, kinds, uses)
}

// RenderArkTSClient renders one ArkTS (.ets) file: every payload type and a typed client.
func RenderArkTSClient(service *contract.Service, opts ArkTSOptions) string {
	opts = opts.withDefaults(service)
	model := BuildClientModel(service, arktsNaming, opts.ClassName)
	fm := buildArkTSFlatMap(model)
	kinds := map[string]DeclKind{}
	for _, item := range fm.decls {
		kinds[item.name] = item.decl.Kind
	}

	uses := map[string]bool{
		"CallOptions": true,
		"MeshCallRpc": true,
	}

	var body strings.Builder
	for _, item := range fm.decls {
		body.WriteString(arktsDecl(item, fm, kinds, uses) + "\n")
	}
	writeArkTSClient(&body, model, opts.ClassName, fm, kinds, uses)

	var imports []string
	for name := range uses {
		imports = append(imports, name)
	}
	sort.Strings(imports)

	var file strings.Builder
	file.WriteString("// Generated by MeshCall. Do not edit manually.\n")
	file.WriteString("// Runtime: meshcall@" + RuntimeRelease + " (meshcall-arkts)\n")
	file.WriteString("import { " + strings.Join(imports, ", ") + " } from " + arktsString(opts.RuntimeImport) + ";\n\n")
	file.WriteString(body.String())
	return file.String()
}

func writeArkTSClient(
	b *strings.Builder, model *ClientModel, className string,
	fm *arktsFlatMap, kinds map[string]DeclKind, uses map[string]bool,
) {
	b.WriteString(arktsDoc(model.Description, ""))
	b.WriteString("export class " + className + " {\n")
	b.WriteString("  /** The service these calls address. */\n")
	b.WriteString("  public static readonly SERVICE_NAME: string = " + arktsString(model.Service.Name) + ";\n\n")
	b.WriteString("  private readonly rpc: MeshCallRpc;\n")
	if model.Targeted {
		b.WriteString("  private readonly boundInstance: string;\n\n")
		b.WriteString("  /** Wraps a Mesh (or any MeshCallRpc); every call goes to instance. */\n")
		b.WriteString("  public constructor(rpc: MeshCallRpc, instance: string) {\n")
		b.WriteString("    this.rpc = rpc;\n")
		b.WriteString("    this.boundInstance = instance;\n")
		b.WriteString("  }\n\n")
		b.WriteString("  /** A copy of the client with default CallOptions applied to every call. */\n")
		b.WriteString("  public withOptions(options: CallOptions): " + className + " {\n")
		b.WriteString("    return new " + className + "(this.rpc.withOptions(options), this.boundInstance);\n")
		b.WriteString("  }\n")
	} else {
		b.WriteString("\n  /** Wraps a Mesh (or any MeshCallRpc). */\n")
		b.WriteString("  public constructor(rpc: MeshCallRpc) {\n")
		b.WriteString("    this.rpc = rpc;\n")
		b.WriteString("  }\n\n")
		b.WriteString("  /** A copy of the client with default CallOptions applied to every call. */\n")
		b.WriteString("  public withOptions(options: CallOptions): " + className + " {\n")
		b.WriteString("    return new " + className + "(this.rpc.withOptions(options));\n")
		b.WriteString("  }\n")
	}

	for _, m := range model.Methods {
		b.WriteString("\n")
		writeArkTSMethod(b, model, className, m, fm, kinds, uses)
	}
	b.WriteString("}\n")
}

func arktsCodecForNamed(name string, kinds map[string]DeclKind) string {
	if k, ok := kinds[name]; ok && (k == DeclEnum || k == DeclAlias) {
		return name + "Codec.CODEC"
	}
	return name + ".CODEC"
}

func writeArkTSMethod(
	b *strings.Builder, model *ClientModel, className string, m ClientMethod,
	fm *arktsFlatMap, kinds map[string]DeclKind, uses map[string]bool,
) {
	doc := strings.TrimSpace(m.Description)
	if m.Deprecated != nil {
		note := "Use " + *m.Deprecated + " instead"
		if *m.Deprecated == "" {
			note = "No replacement"
		}
		if doc != "" {
			doc += "\n@deprecated " + note
		} else {
			doc = "@deprecated " + note
		}
	}
	b.WriteString(arktsDoc(doc, "  "))

	// Build method parameters. For client_stream, `items` is a required parameter
	// right before `options`, so any optional request parameter preceding it must
	// not use `?` (use `| undefined` or a literal default instead).
	var params []string
	requestExpr := "new " + m.Request + "()"
	if m.WholeRequest {
		params = append(params, "request: "+m.Request)
		requestExpr = "request"
	} else if len(m.Params) > 0 {
		hasReqAfter := make([]bool, len(m.Params))
		seenReq := m.Shape == "client_stream"
		for i := len(m.Params) - 1; i >= 0; i-- {
			hasReqAfter[i] = seenReq
			if !m.Params[i].Field.Optional || m.Params[i].Field.RequiredNull {
				seenReq = true
			}
		}
		for i, p := range m.Params {
			typ := arktsType(p.Field.Type, fm, uses)
			switch {
			case p.Field.RequiredNull:
				params = append(params, p.Label+": "+typ+" | null")
			case p.Field.Optional:
				literal, ok := "", false
				if p.Field.HasDefault {
					literal, ok = arktsLiteral(p.Field.Default, p.Field.Type.Kind)
				}
				if ok {
					params = append(params, p.Label+": "+typ+" = "+literal)
				} else if hasReqAfter[i] {
					params = append(params, p.Label+": "+typ+" | undefined")
				} else {
					params = append(params, p.Label+"?: "+typ)
				}
			default:
				params = append(params, p.Label+": "+typ)
			}
		}
		var args []string
		for _, p := range m.RequestArgs {
			args = append(args, p.Label)
		}
		requestExpr = "new " + m.Request + "(" + strings.Join(args, ", ") + ")"
	}

	var optExpr string
	if m.Shape == "duplex" {
		uses["DuplexCallOptions"] = true
		params = append(params, "options?: DuplexCallOptions")
		optExpr = "options ?? DuplexCallOptions.DEFAULT"
		if model.Targeted {
			optExpr = "(" + optExpr + ").withInstance(this.boundInstance)"
		}
	} else {
		if m.Shape == "client_stream" {
			uses["ClientInputSource"] = true
			params = append(params, "items: Array<"+m.Input+"> | ClientInputSource<"+m.Input+">")
		}
		params = append(params, "options?: CallOptions")
		optExpr = "options ?? CallOptions.DEFAULT"
		if m.Idempotent {
			optExpr = "(" + optExpr + ").withIdempotent(true)"
		}
		if model.Targeted {
			optExpr = "(" + optExpr + ").withInstance(this.boundInstance)"
		}
	}

	reqCodec := arktsCodecForNamed(m.Request, kinds)
	methodLit := arktsString(m.Wire)
	svcExpr := className + ".SERVICE_NAME"

	switch m.Shape {
	case "unary":
		resCodec := arktsCodecForNamed(m.Response, kinds)
		b.WriteString("  public " + m.Name + "(" + strings.Join(params, ", ") + "): Promise<" + m.Response + "> {\n")
		b.WriteString("    return this.rpc.unary<" + m.Request + ", " + m.Response + ">(\n")
		b.WriteString("      " + svcExpr + ",\n")
		b.WriteString("      " + methodLit + ",\n")
		b.WriteString("      " + requestExpr + ",\n")
		b.WriteString("      " + reqCodec + ",\n")
		b.WriteString("      " + resCodec + ",\n")
		b.WriteString("      " + optExpr + ",\n")
		b.WriteString("    );\n")
		b.WriteString("  }\n")
	case "server_stream":
		uses["ServerStream"] = true
		outCodec := arktsCodecForNamed(m.Output, kinds)
		b.WriteString("  public " + m.Name + "(" + strings.Join(params, ", ") + "): Promise<ServerStream<" + m.Output + ">> {\n")
		b.WriteString("    return this.rpc.serverStream<" + m.Request + ", " + m.Output + ">(\n")
		b.WriteString("      " + svcExpr + ",\n")
		b.WriteString("      " + methodLit + ",\n")
		b.WriteString("      " + requestExpr + ",\n")
		b.WriteString("      " + reqCodec + ",\n")
		b.WriteString("      " + outCodec + ",\n")
		b.WriteString("      " + optExpr + ",\n")
		b.WriteString("    );\n")
		b.WriteString("  }\n")
	case "client_stream":
		inCodec := arktsCodecForNamed(m.Input, kinds)
		resCodec := arktsCodecForNamed(m.Response, kinds)
		b.WriteString("  public " + m.Name + "(" + strings.Join(params, ", ") + "): Promise<" + m.Response + "> {\n")
		b.WriteString("    return this.rpc.clientStream<" + m.Request + ", " + m.Input + ", " + m.Response + ">(\n")
		b.WriteString("      " + svcExpr + ",\n")
		b.WriteString("      " + methodLit + ",\n")
		b.WriteString("      " + requestExpr + ",\n")
		b.WriteString("      items,\n")
		b.WriteString("      " + reqCodec + ",\n")
		b.WriteString("      " + inCodec + ",\n")
		b.WriteString("      " + resCodec + ",\n")
		b.WriteString("      " + optExpr + ",\n")
		b.WriteString("    );\n")
		b.WriteString("  }\n")
	case "duplex":
		uses["DuplexCall"] = true
		inCodec := arktsCodecForNamed(m.Input, kinds)
		outCodec := arktsCodecForNamed(m.Output, kinds)
		b.WriteString("  public " + m.Name + "(" + strings.Join(params, ", ") + "): Promise<DuplexCall<" + m.Input + ", " + m.Output + ">> {\n")
		b.WriteString("    return this.rpc.duplex<" + m.Request + ", " + m.Input + ", " + m.Output + ">(\n")
		b.WriteString("      " + svcExpr + ",\n")
		b.WriteString("      " + methodLit + ",\n")
		b.WriteString("      " + requestExpr + ",\n")
		b.WriteString("      " + reqCodec + ",\n")
		b.WriteString("      " + inCodec + ",\n")
		b.WriteString("      " + outCodec + ",\n")
		b.WriteString("      " + optExpr + ",\n")
		b.WriteString("    );\n")
		b.WriteString("  }\n")
	}
}
