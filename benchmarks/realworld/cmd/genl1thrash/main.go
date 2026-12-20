package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/pluginpb"
)

const numPolyTypes = 256

func strPtr(s string) *string { return &s }
func int32Ptr(v int32) *int32 { return &v }
func boolPtr(b bool) *bool    { return &b }
func labelPtr(l descriptorpb.FieldDescriptorProto_Label) *descriptorpb.FieldDescriptorProto_Label {
	return &l
}
func typePtr(t descriptorpb.FieldDescriptorProto_Type) *descriptorpb.FieldDescriptorProto_Type {
	return &t
}

func findPlugin(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	if out, err := exec.Command("go", "env", "GOPATH").Output(); err == nil {
		cand := filepath.Join(strings.TrimSpace(string(out)), "bin", name)
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	panic(fmt.Sprintf("%s not found on PATH or in GOPATH/bin", name))
}

func mapEntryDesc(name string, valType descriptorpb.FieldDescriptorProto_Type, valTypeName string) *descriptorpb.DescriptorProto {
	valField := &descriptorpb.FieldDescriptorProto{
		Name:     strPtr("value"),
		Number:   int32Ptr(2),
		Label:    labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL),
		Type:     typePtr(valType),
		JsonName: strPtr("value"),
	}
	if valTypeName != "" {
		valField.TypeName = strPtr(valTypeName)
	}
	return &descriptorpb.DescriptorProto{
		Name: strPtr(name),
		Options: &descriptorpb.MessageOptions{
			MapEntry: boolPtr(true),
		},
		Field: []*descriptorpb.FieldDescriptorProto{
			{
				Name:     strPtr("key"),
				Number:   int32Ptr(1),
				Label:    labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL),
				Type:     typePtr(descriptorpb.FieldDescriptorProto_TYPE_STRING),
				JsonName: strPtr("key"),
			},
			valField,
		},
	}
}

func buildProto3File() *descriptorpb.FileDescriptorProto {
	fd := &descriptorpb.FileDescriptorProto{
		Name:    strPtr("l1thrash_p3.proto"),
		Package: strPtr("l1thrash.v1"),
		Syntax:  strPtr("proto3"),
		Options: &descriptorpb.FileOptions{
			GoPackage: strPtr("google.golang.org/protobuf/benchmarks/realworld/gen;gen"),
		},
		EnumType: []*descriptorpb.EnumDescriptorProto{
			{
				Name: strPtr("StatusKind"),
				Value: []*descriptorpb.EnumValueDescriptorProto{
					{Name: strPtr("STATUS_UNSPECIFIED"), Number: int32Ptr(0)},
					{Name: strPtr("STATUS_OK"), Number: int32Ptr(1)},
					{Name: strPtr("STATUS_WARN"), Number: int32Ptr(2)},
					{Name: strPtr("STATUS_ERR"), Number: int32Ptr(3)},
				},
			},
		},
	}

	// Small child message used inside MegaWide256 and DeepNode.
	leafMsg := &descriptorpb.DescriptorProto{
		Name: strPtr("MetricPoint"),
		Field: []*descriptorpb.FieldDescriptorProto{
			{Name: strPtr("ts_nano"), Number: int32Ptr(1), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_INT64), JsonName: strPtr("tsNano")},
			{Name: strPtr("metric_name"), Number: int32Ptr(2), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_STRING), JsonName: strPtr("metricName")},
			{Name: strPtr("val"), Number: int32Ptr(3), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_DOUBLE), JsonName: strPtr("val")},
			{Name: strPtr("flags"), Number: int32Ptr(4), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_UINT32), JsonName: strPtr("flags")},
		},
	}
	fd.MessageType = append(fd.MessageType, leafMsg)

	// 1. MegaWide256: 256 fields spanning field numbers 1..320 (1-byte & 2-byte tags,
	// scalars, strings, bytes, proto3 optional, oneofs, maps, repeated slices, submessages).
	wide := &descriptorpb.DescriptorProto{
		Name: strPtr("MegaWide256"),
		OneofDecl: []*descriptorpb.OneofDescriptorProto{
			{Name: strPtr("payload_a")}, // index 0
			{Name: strPtr("payload_b")}, // index 1
		},
	}
	synthOneofIdx := int32(2)
	fnum := int32(1)
	for i := 0; i < 248; i++ {
		if i%17 == 16 {
			fnum += 3 // create realistic field-number gaps
		}
		fname := fmt.Sprintf("f_%03d", i)
		jname := fmt.Sprintf("f%03d", i)
		var f *descriptorpb.FieldDescriptorProto
		switch i % 16 {
		case 0:
			f = &descriptorpb.FieldDescriptorProto{Name: strPtr(fname), Number: int32Ptr(fnum), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_INT64), JsonName: strPtr(jname)}
		case 1:
			f = &descriptorpb.FieldDescriptorProto{Name: strPtr(fname), Number: int32Ptr(fnum), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_STRING), JsonName: strPtr(jname)}
		case 2:
			f = &descriptorpb.FieldDescriptorProto{Name: strPtr(fname), Number: int32Ptr(fnum), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_UINT32), JsonName: strPtr(jname)}
		case 3:
			f = &descriptorpb.FieldDescriptorProto{Name: strPtr(fname), Number: int32Ptr(fnum), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_DOUBLE), JsonName: strPtr(jname)}
		case 4:
			f = &descriptorpb.FieldDescriptorProto{Name: strPtr(fname), Number: int32Ptr(fnum), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_BOOL), JsonName: strPtr(jname)}
		case 5:
			// proto3 optional string!
			wide.OneofDecl = append(wide.OneofDecl, &descriptorpb.OneofDescriptorProto{Name: strPtr("_" + fname)})
			idx := synthOneofIdx
			synthOneofIdx++
			f = &descriptorpb.FieldDescriptorProto{Name: strPtr(fname), Number: int32Ptr(fnum), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_STRING), OneofIndex: int32Ptr(idx), Proto3Optional: boolPtr(true), JsonName: strPtr(jname)}
		case 6:
			// proto3 optional int64!
			wide.OneofDecl = append(wide.OneofDecl, &descriptorpb.OneofDescriptorProto{Name: strPtr("_" + fname)})
			idx := synthOneofIdx
			synthOneofIdx++
			f = &descriptorpb.FieldDescriptorProto{Name: strPtr(fname), Number: int32Ptr(fnum), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_INT64), OneofIndex: int32Ptr(idx), Proto3Optional: boolPtr(true), JsonName: strPtr(jname)}
		case 7:
			f = &descriptorpb.FieldDescriptorProto{Name: strPtr(fname), Number: int32Ptr(fnum), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_BYTES), JsonName: strPtr(jname)}
		case 8:
			f = &descriptorpb.FieldDescriptorProto{Name: strPtr(fname), Number: int32Ptr(fnum), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_REPEATED), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_INT32), JsonName: strPtr(jname)}
		case 9:
			f = &descriptorpb.FieldDescriptorProto{Name: strPtr(fname), Number: int32Ptr(fnum), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_REPEATED), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_ENUM), TypeName: strPtr(".l1thrash.v1.StatusKind"), JsonName: strPtr(jname)}
		case 10:
			f = &descriptorpb.FieldDescriptorProto{Name: strPtr(fname), Number: int32Ptr(fnum), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_REPEATED), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_STRING), JsonName: strPtr(jname)}
		case 11:
			f = &descriptorpb.FieldDescriptorProto{Name: strPtr(fname), Number: int32Ptr(fnum), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_MESSAGE), TypeName: strPtr(".l1thrash.v1.MetricPoint"), JsonName: strPtr(jname)}
		case 12:
			f = &descriptorpb.FieldDescriptorProto{Name: strPtr(fname), Number: int32Ptr(fnum), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_REPEATED), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_MESSAGE), TypeName: strPtr(".l1thrash.v1.MetricPoint"), JsonName: strPtr(jname)}
		case 13:
			entryName := fmt.Sprintf("F%03dEntry", i)
			wide.NestedType = append(wide.NestedType, mapEntryDesc(entryName, descriptorpb.FieldDescriptorProto_TYPE_STRING, ""))
			f = &descriptorpb.FieldDescriptorProto{Name: strPtr(fname), Number: int32Ptr(fnum), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_REPEATED), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_MESSAGE), TypeName: strPtr(".l1thrash.v1.MegaWide256." + entryName), JsonName: strPtr(jname)}
		case 14:
			entryName := fmt.Sprintf("F%03dEntry", i)
			wide.NestedType = append(wide.NestedType, mapEntryDesc(entryName, descriptorpb.FieldDescriptorProto_TYPE_INT64, ""))
			f = &descriptorpb.FieldDescriptorProto{Name: strPtr(fname), Number: int32Ptr(fnum), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_REPEATED), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_MESSAGE), TypeName: strPtr(".l1thrash.v1.MegaWide256." + entryName), JsonName: strPtr(jname)}
		case 15:
			f = &descriptorpb.FieldDescriptorProto{Name: strPtr(fname), Number: int32Ptr(fnum), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_SINT64), JsonName: strPtr(jname)}
		}
		wide.Field = append(wide.Field, f)
		fnum++
	}
	// Add 8 oneof branches across payload_a and payload_b.
	oneofTypes := []descriptorpb.FieldDescriptorProto_Type{
		descriptorpb.FieldDescriptorProto_TYPE_STRING,
		descriptorpb.FieldDescriptorProto_TYPE_INT64,
		descriptorpb.FieldDescriptorProto_TYPE_DOUBLE,
		descriptorpb.FieldDescriptorProto_TYPE_MESSAGE,
	}
	for k := 0; k < 8; k++ {
		fname := fmt.Sprintf("choice_%d", k)
		t := oneofTypes[k%4]
		f := &descriptorpb.FieldDescriptorProto{
			Name:       strPtr(fname),
			Number:     int32Ptr(fnum),
			Label:      labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL),
			Type:       typePtr(t),
			OneofIndex: int32Ptr(int32(k / 4)),
			JsonName:   strPtr(fmt.Sprintf("choice%d", k)),
		}
		if t == descriptorpb.FieldDescriptorProto_TYPE_MESSAGE {
			f.TypeName = strPtr(".l1thrash.v1.MetricPoint")
		}
		wide.Field = append(wide.Field, f)
		fnum++
	}
	fd.MessageType = append(fd.MessageType, wide)

	// 2. GraphNode: recursive pointer-chasing graph with map<string, *GraphNode>, repeated *GraphNode, and oneof value.
	graphNode := &descriptorpb.DescriptorProto{
		Name: strPtr("GraphNode"),
		NestedType: []*descriptorpb.DescriptorProto{
			mapEntryDesc("ChildrenEntry", descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, ".l1thrash.v1.GraphNode"),
			mapEntryDesc("LabelsEntry", descriptorpb.FieldDescriptorProto_TYPE_STRING, ""),
		},
		OneofDecl: []*descriptorpb.OneofDescriptorProto{
			{Name: strPtr("node_val")},
		},
		Field: []*descriptorpb.FieldDescriptorProto{
			{Name: strPtr("id"), Number: int32Ptr(1), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_STRING), JsonName: strPtr("id")},
			{Name: strPtr("revision"), Number: int32Ptr(2), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_UINT64), JsonName: strPtr("revision")},
			{Name: strPtr("kind"), Number: int32Ptr(3), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_ENUM), TypeName: strPtr(".l1thrash.v1.StatusKind"), JsonName: strPtr("kind")},
			{Name: strPtr("str_val"), Number: int32Ptr(4), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_STRING), OneofIndex: int32Ptr(0), JsonName: strPtr("strVal")},
			{Name: strPtr("int_val"), Number: int32Ptr(5), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_INT64), OneofIndex: int32Ptr(0), JsonName: strPtr("intVal")},
			{Name: strPtr("num_val"), Number: int32Ptr(6), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_DOUBLE), OneofIndex: int32Ptr(0), JsonName: strPtr("numVal")},
			{Name: strPtr("point_val"), Number: int32Ptr(7), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_MESSAGE), TypeName: strPtr(".l1thrash.v1.MetricPoint"), OneofIndex: int32Ptr(0), JsonName: strPtr("pointVal")},
			{Name: strPtr("labels"), Number: int32Ptr(8), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_REPEATED), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_MESSAGE), TypeName: strPtr(".l1thrash.v1.GraphNode.LabelsEntry"), JsonName: strPtr("labels")},
			{Name: strPtr("children"), Number: int32Ptr(9), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_REPEATED), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_MESSAGE), TypeName: strPtr(".l1thrash.v1.GraphNode.ChildrenEntry"), JsonName: strPtr("children")},
			{Name: strPtr("edges"), Number: int32Ptr(10), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_REPEATED), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_MESSAGE), TypeName: strPtr(".l1thrash.v1.GraphNode"), JsonName: strPtr("edges")},
			{Name: strPtr("weights"), Number: int32Ptr(11), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_REPEATED), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_DOUBLE), JsonName: strPtr("weights")},
		},
	}
	fd.MessageType = append(fd.MessageType, graphNode)

	// 3. PolyMsg000..PolyMsg255: 256 distinct complex schemas with nested submessage, oneof, proto3 optional, maps, and >15 field numbers.
	for i := 0; i < numPolyTypes; i++ {
		msgName := fmt.Sprintf("PolyMsg%03d", i)
		subName := fmt.Sprintf("PolySub%03d", i)
		subFull := fmt.Sprintf(".l1thrash.v1.%s", subName)
		sub := &descriptorpb.DescriptorProto{
			Name: strPtr(subName),
			Field: []*descriptorpb.FieldDescriptorProto{
				{Name: strPtr("k"), Number: int32Ptr(1), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_STRING), JsonName: strPtr("k")},
				{Name: strPtr("n"), Number: int32Ptr(2), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_INT64), JsonName: strPtr("n")},
				{Name: strPtr("codes"), Number: int32Ptr(3), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_REPEATED), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_INT32), JsonName: strPtr("codes")},
			},
		}
		fd.MessageType = append(fd.MessageType, sub)

		shift := int32(i % 7)
		msg := &descriptorpb.DescriptorProto{
			Name: strPtr(msgName),
			NestedType: []*descriptorpb.DescriptorProto{
				mapEntryDesc("MetaEntry", descriptorpb.FieldDescriptorProto_TYPE_STRING, ""),
			},
			OneofDecl: []*descriptorpb.OneofDescriptorProto{
				{Name: strPtr("detail")},
				{Name: strPtr("_opt_note")},
			},
			Field: []*descriptorpb.FieldDescriptorProto{
				{Name: strPtr("trace_id"), Number: int32Ptr(1), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_BYTES), JsonName: strPtr("traceId")},
				{Name: strPtr("seq"), Number: int32Ptr(2 + shift), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_UINT64), JsonName: strPtr("seq")},
				{Name: strPtr("service"), Number: int32Ptr(10 + shift), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_STRING), JsonName: strPtr("service")},
				{Name: strPtr("route"), Number: int32Ptr(12 + shift), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_STRING), JsonName: strPtr("route")},
				{Name: strPtr("status"), Number: int32Ptr(14 + shift), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_ENUM), TypeName: strPtr(".l1thrash.v1.StatusKind"), JsonName: strPtr("status")},
				{Name: strPtr("latency_ms"), Number: int32Ptr(17 + shift), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_DOUBLE), JsonName: strPtr("latencyMs")},
				{Name: strPtr("opt_note"), Number: int32Ptr(20 + shift), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_STRING), OneofIndex: int32Ptr(1), Proto3Optional: boolPtr(true), JsonName: strPtr("optNote")},
				{Name: strPtr("err_msg"), Number: int32Ptr(22 + shift), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_STRING), OneofIndex: int32Ptr(0), JsonName: strPtr("errMsg")},
				{Name: strPtr("ret_code"), Number: int32Ptr(23 + shift), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_INT64), OneofIndex: int32Ptr(0), JsonName: strPtr("retCode")},
				{Name: strPtr("meta"), Number: int32Ptr(25 + shift), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_REPEATED), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_MESSAGE), TypeName: strPtr(fmt.Sprintf(".l1thrash.v1.%s.MetaEntry", msgName)), JsonName: strPtr("meta")},
				{Name: strPtr("items"), Number: int32Ptr(28 + shift), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_REPEATED), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_MESSAGE), TypeName: strPtr(subFull), JsonName: strPtr("items")},
				{Name: strPtr("buckets"), Number: int32Ptr(31 + shift), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_REPEATED), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_INT32), JsonName: strPtr("buckets")},
				{Name: strPtr("tags"), Number: int32Ptr(35 + shift), Label: labelPtr(descriptorpb.FieldDescriptorProto_LABEL_REPEATED), Type: typePtr(descriptorpb.FieldDescriptorProto_TYPE_STRING), JsonName: strPtr("tags")},
			},
		}
		fd.MessageType = append(fd.MessageType, msg)
	}
	return fd
}

func buildProto2File() *descriptorpb.FileDescriptorProto {
	fd := &descriptorpb.FileDescriptorProto{
		Name:    strPtr("l1thrash_p2.proto"),
		Package: strPtr("l1thrash.v1"),
		Syntax:  strPtr("proto2"),
		Options: &descriptorpb.FileOptions{
			GoPackage: strPtr("google.golang.org/protobuf/benchmarks/realworld/gen;gen"),
		},
	}
	p2 := &descriptorpb.DescriptorProto{
		Name: strPtr("Proto2Wide128"),
	}
	for i := 0; i < 128; i++ {
		fnum := int32(i + 1)
		fname := fmt.Sprintf("p_%03d", i)
		jname := fmt.Sprintf("p%03d", i)
		var t descriptorpb.FieldDescriptorProto_Type
		label := descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL
		switch i % 8 {
		case 0:
			t = descriptorpb.FieldDescriptorProto_TYPE_INT64
		case 1:
			t = descriptorpb.FieldDescriptorProto_TYPE_STRING
		case 2:
			t = descriptorpb.FieldDescriptorProto_TYPE_INT32
		case 3:
			t = descriptorpb.FieldDescriptorProto_TYPE_DOUBLE
		case 4:
			t = descriptorpb.FieldDescriptorProto_TYPE_BOOL
		case 5:
			t = descriptorpb.FieldDescriptorProto_TYPE_UINT64
		case 6:
			t = descriptorpb.FieldDescriptorProto_TYPE_BYTES
		case 7:
			t = descriptorpb.FieldDescriptorProto_TYPE_INT64
			label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED
		}
		p2.Field = append(p2.Field, &descriptorpb.FieldDescriptorProto{
			Name:     strPtr(fname),
			Number:   int32Ptr(fnum),
			Label:    labelPtr(label),
			Type:     typePtr(t),
			JsonName: strPtr(jname),
		})
	}
	fd.MessageType = append(fd.MessageType, p2)
	return fd
}

func runPlugin(pluginPath, param string, fds []*descriptorpb.FileDescriptorProto, outDir string) {
	names := make([]string, len(fds))
	for i, fd := range fds {
		names[i] = fd.GetName()
	}
	req := &pluginpb.CodeGeneratorRequest{
		FileToGenerate: names,
		Parameter:      strPtr(param),
		ProtoFile:      fds,
	}
	in, err := proto.Marshal(req)
	if err != nil {
		panic(err)
	}
	cmd := exec.Command(pluginPath)
	cmd.Stdin = bytes.NewReader(in)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "%s stderr: %s\n", pluginPath, stderr.String())
		panic(err)
	}
	var resp pluginpb.CodeGeneratorResponse
	if err := proto.Unmarshal(stdout.Bytes(), &resp); err != nil {
		panic(err)
	}
	if resp.Error != nil {
		panic(*resp.Error)
	}
	for _, f := range resp.File {
		dst := filepath.Join(outDir, filepath.Base(f.GetName()))
		if err := os.WriteFile(dst, []byte(f.GetContent()), 0644); err != nil {
			panic(err)
		}
		fmt.Printf("wrote %s (%d bytes)\n", dst, len(f.GetContent()))
	}
}

func generatePolyHarness(outDir string) {
	var buf bytes.Buffer
	buf.WriteString("package gen\n\nimport (\n\t\"fmt\"\n\t\"google.golang.org/protobuf/proto\"\n)\n\n")
	buf.WriteString("type VTBenchMessage interface {\n\tproto.Message\n\tMarshalVT() ([]byte, error)\n\tUnmarshalVT([]byte) error\n}\n\n")
	buf.WriteString("func BuildPolyWorkingSet(totalInstances int) ([]VTBenchMessage, []func() VTBenchMessage) {\n")
	buf.WriteString("\tmsgs := make([]VTBenchMessage, totalInstances)\n")
	buf.WriteString("\tfactories := make([]func() VTBenchMessage, totalInstances)\n")
	buf.WriteString("\tfor idx := 0; idx < totalInstances; idx++ {\n")
	buf.WriteString("\t\tnote := fmt.Sprintf(\"note-%04d-region-eu-central\", idx)\n")
	buf.WriteString("\t\tswitch idx % 256 {\n")
	for i := 0; i < numPolyTypes; i++ {
		fmt.Fprintf(&buf, "\t\tcase %d:\n", i)
		if i%2 == 0 {
			fmt.Fprintf(&buf, "\t\t\tmsgs[idx] = &PolyMsg%03d{TraceId: []byte(\"0123456789abcdef\"), Seq: uint64(100000+idx), Service: fmt.Sprintf(\"svc-mesh-%%03d\", idx%%64), Route: \"/api/v2/clusters/endpoints/sync\", Status: StatusKind_STATUS_OK, LatencyMs: 12.75 + float64(idx%%50), OptNote: &note, Detail: &PolyMsg%03d_ErrMsg{ErrMsg: \"none\"}, Meta: map[string]string{\"cluster\": \"prod-eu-1\", \"pod\": fmt.Sprintf(\"pod-%%04d\", idx), \"az\": \"eu-central-1a\", \"version\": \"v1.31.2\"}, Items: []*PolySub%03d{{K: \"cpu\", N: int64(idx*10 + 1), Codes: []int32{200, 204, 206}}, {K: \"mem\", N: int64(idx*20 + 2), Codes: []int32{100, 200}}, {K: \"net\", N: int64(idx*30 + 3), Codes: []int32{200, 301, 404, 500}}}, Buckets: []int32{1, 5, 10, 25, 50, 100, 250, 500}, Tags: []string{\"grpc\", \"envoy\", \"otel\", \"ebpf\"}}\n", i, i, i)
		} else {
			fmt.Fprintf(&buf, "\t\t\tmsgs[idx] = &PolyMsg%03d{TraceId: []byte(\"fedcba9876543210\"), Seq: uint64(200000+idx), Service: fmt.Sprintf(\"svc-ing-%%03d\", idx%%64), Route: \"/v1/traces/export\", Status: StatusKind_STATUS_WARN, LatencyMs: 48.25, Detail: &PolyMsg%03d_RetCode{RetCode: int64(idx)}, Meta: map[string]string{\"env\": \"staging\", \"node\": fmt.Sprintf(\"node-%%04d\", idx), \"mesh\": \"cilium\"}, Items: []*PolySub%03d{{K: \"rx\", N: int64(idx), Codes: []int32{1, 2, 3}}, {K: \"tx\", N: int64(idx*2), Codes: []int32{4, 5}}}, Buckets: []int32{2, 4, 8, 16, 32, 64}, Tags: []string{\"k8s\", \"etcd\", \"prom\"}}\n", i, i, i)
		}
		fmt.Fprintf(&buf, "\t\t\tfactories[idx] = func() VTBenchMessage { return &PolyMsg%03d{} }\n", i)
	}
	buf.WriteString("\t\t}\n\t}\n\treturn msgs, factories\n}\n")

	// Also generate helpers to populate MegaWide256 and Proto2Wide128 sparsely across 64 distinct patterns!
	buf.WriteString("\nfunc BuildMegaWideSamples(count int) []*MegaWide256 {\n")
	buf.WriteString("\tout := make([]*MegaWide256, count)\n")
	buf.WriteString("\tfor s := 0; s < count; s++ {\n")
	buf.WriteString("\t\tm := &MegaWide256{}\n")
	for i := 0; i < 248; i++ {
		// Populate ~35% of fields depending on (s + i) so different instances skip 2..5 fields in varied patterns!
		fmt.Fprintf(&buf, "\t\tif (s*7 + %d) %% 11 < 4 {\n", i)
		switch i % 16 {
		case 0:
			fmt.Fprintf(&buf, "\t\t\tm.F_%03d = int64(1000000 + s*100 + %d)\n", i, i)
		case 1:
			fmt.Fprintf(&buf, "\t\t\tm.F_%03d = fmt.Sprintf(\"wide-str-val-%%02d-%03d\", s, %d)\n", i, i, i)
		case 2:
			fmt.Fprintf(&buf, "\t\t\tm.F_%03d = uint32(500 + s + %d)\n", i, i)
		case 3:
			fmt.Fprintf(&buf, "\t\t\tm.F_%03d = float64(s)*1.5 + %d.25\n", i, i)
		case 4:
			fmt.Fprintf(&buf, "\t\t\tm.F_%03d = true\n", i)
		case 5:
			fmt.Fprintf(&buf, "\t\t\tv := fmt.Sprintf(\"opt-str-%%02d-%03d\", s, %d); m.F_%03d = &v\n", i, i, i)
		case 6:
			fmt.Fprintf(&buf, "\t\t\tv := int64(900000 + s + %d); m.F_%03d = &v\n", i, i)
		case 7:
			fmt.Fprintf(&buf, "\t\t\tm.F_%03d = []byte(\"raw-payload-bytes-012345\")\n", i)
		case 8:
			fmt.Fprintf(&buf, "\t\t\tm.F_%03d = []int32{10, 20, 300, 4000, int32(s+%d)}\n", i, i)
		case 9:
			fmt.Fprintf(&buf, "\t\t\tm.F_%03d = []StatusKind{StatusKind_STATUS_OK, StatusKind_STATUS_WARN, StatusKind_STATUS_ERR}\n", i)
		case 10:
			fmt.Fprintf(&buf, "\t\t\tm.F_%03d = []string{\"alpha\", \"beta-service\", \"gamma-node\"}\n", i)
		case 11:
			fmt.Fprintf(&buf, "\t\t\tm.F_%03d = &MetricPoint{TsNano: 1700000000000 + int64(s), MetricName: \"http_req_dur\", Val: 99.5, Flags: 1}\n", i)
		case 12:
			fmt.Fprintf(&buf, "\t\t\tm.F_%03d = []*MetricPoint{{TsNano: 1700000000001, MetricName: \"cpu_usage\", Val: 0.72, Flags: 2}, {TsNano: 1700000000002, MetricName: \"mem_rss\", Val: 4096.0, Flags: 3}}\n", i)
		case 13:
			fmt.Fprintf(&buf, "\t\t\tm.F_%03d = map[string]string{\"k1\": \"val-1\", \"k2\": \"val-2\", \"region\": \"eu-west-1\"}\n", i)
		case 14:
			fmt.Fprintf(&buf, "\t\t\tm.F_%03d = map[string]int64{\"hits\": 420, \"misses\": 17}\n", i)
		case 15:
			fmt.Fprintf(&buf, "\t\t\tm.F_%03d = -int64(5000 + s*%d)\n", i, i+1)
		}
		buf.WriteString("\t\t}\n")
	}
	buf.WriteString("\t\tm.PayloadA = &MegaWide256_Choice_0{Choice_0: \"active-oneof-branch\"}\n")
	buf.WriteString("\t\tm.PayloadB = &MegaWide256_Choice_7{Choice_7: &MetricPoint{TsNano: 1700000099999, MetricName: \"oneof_pt\", Val: 3.14, Flags: 7}}\n")
	buf.WriteString("\t\tout[s] = m\n\t}\n\treturn out\n}\n")

	buf.WriteString("\nfunc BuildProto2WideSamples(count int) []*Proto2Wide128 {\n")
	buf.WriteString("\tout := make([]*Proto2Wide128, count)\n")
	buf.WriteString("\tfor s := 0; s < count; s++ {\n")
	buf.WriteString("\t\tm := &Proto2Wide128{}\n")
	for i := 0; i < 128; i++ {
		fmt.Fprintf(&buf, "\t\tif (s*5 + %d) %% 9 < 4 {\n", i)
		switch i % 8 {
		case 0:
			fmt.Fprintf(&buf, "\t\t\tv := int64(10000 + s*10 + %d); m.P_%03d = &v\n", i, i)
		case 1:
			fmt.Fprintf(&buf, "\t\t\tv := fmt.Sprintf(\"p2-str-%%02d-%03d\", s, %d); m.P_%03d = &v\n", i, i, i)
		case 2:
			fmt.Fprintf(&buf, "\t\t\tv := int32(200 + %d); m.P_%03d = &v\n", i, i)
		case 3:
			fmt.Fprintf(&buf, "\t\t\tv := float64(%d) * 2.5; m.P_%03d = &v\n", i, i)
		case 4:
			fmt.Fprintf(&buf, "\t\t\tv := %v; m.P_%03d = &v\n", i%2 == 0, i)
		case 5:
			fmt.Fprintf(&buf, "\t\t\tv := uint64(800000 + %d); m.P_%03d = &v\n", i, i)
		case 6:
			fmt.Fprintf(&buf, "\t\t\tm.P_%03d = []byte(\"proto2-bytes-segment\")\n", i)
		case 7:
			fmt.Fprintf(&buf, "\t\t\tm.P_%03d = []int64{100, 200, 3000, 40000}\n", i)
		}
		buf.WriteString("\t\t}\n")
	}
	buf.WriteString("\t\tout[s] = m\n\t}\n\treturn out\n}\n")

	dst := filepath.Join(outDir, "harness.go")
	if err := os.WriteFile(dst, buf.Bytes(), 0644); err != nil {
		panic(err)
	}
	fmt.Printf("wrote %s (%d bytes)\n", dst, buf.Len())
}

func main() {
	outDir := "gen"
	if err := os.MkdirAll(outDir, 0755); err != nil {
		panic(err)
	}
	fds := []*descriptorpb.FileDescriptorProto{
		buildProto3File(),
		buildProto2File(),
	}
	runPlugin(findPlugin("protoc-gen-go"), "paths=source_relative", fds, outDir)
	runPlugin(findPlugin("protoc-gen-go-vtproto"), "paths=source_relative,features=marshal+unmarshal+size", fds, outDir)
	generatePolyHarness(outDir)
}
