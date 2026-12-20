package realworld

import (
	"fmt"
	"math/rand"
	"testing"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpointv3 "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	dto "github.com/prometheus/client_model/go"
	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/benchmarks/realworld/gen"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func strPtr(s string) *string   { return &s }
func f64Ptr(v float64) *float64 { return &v }
func u64Ptr(v uint64) *uint64   { return &v }

func buildOTelTraces() *coltracepb.ExportTraceServiceRequest {
	spans := make([]*tracepb.Span, 24)
	for i := range spans {
		spans[i] = &tracepb.Span{
			TraceId:           []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, byte(i)},
			SpanId:            []byte{1, 2, 3, 4, 5, 6, 7, byte(i)},
			ParentSpanId:      []byte{0, 1, 2, 3, 4, 5, 6, 7},
			Name:              fmt.Sprintf("grpc.checkout.OrderService/PlaceOrder-%02d", i),
			Kind:              tracepb.Span_SPAN_KIND_SERVER,
			StartTimeUnixNano: uint64(1700000000000000000 + i*1000000),
			EndTimeUnixNano:   uint64(1700000000005000000 + i*1000000),
			Attributes: []*commonpb.KeyValue{
				{Key: "rpc.system", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "grpc"}}},
				{Key: "rpc.service", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "checkout.OrderService"}}},
				{Key: "rpc.grpc.status_code", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 0}}},
				{Key: "net.peer.ip", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: fmt.Sprintf("10.42.%d.%d", i/8, i%256)}}},
				{Key: "http.retry", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: i%3 == 0}}},
				{Key: "load.factor", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: 0.85}}},
				{Key: "tags", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{
					Values: []*commonpb.AnyValue{
						{Value: &commonpb.AnyValue_StringValue{StringValue: "canary"}},
						{Value: &commonpb.AnyValue_StringValue{StringValue: "eu-central-1"}},
					},
				}}}},
			},
			Events: []*tracepb.Span_Event{
				{
					TimeUnixNano: uint64(1700000000001000000 + i*1000000),
					Name:         "message.sent",
					Attributes: []*commonpb.KeyValue{
						{Key: "message.id", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: int64(i + 1)}}},
						{Key: "message.uncompressed_size", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 4096}}},
					},
				},
			},
			Status: &tracepb.Status{Code: tracepb.Status_STATUS_CODE_OK},
		}
	}
	return &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{
			{
				Resource: &resourcepb.Resource{
					Attributes: []*commonpb.KeyValue{
						{Key: "service.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "checkout-service"}}},
						{Key: "k8s.pod.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "checkout-7d9f8b6c5-x2k9p"}}},
						{Key: "k8s.namespace.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "production"}}},
					},
				},
				ScopeSpans: []*tracepb.ScopeSpans{
					{
						Scope: &commonpb.InstrumentationScope{Name: "go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc", Version: "0.56.0"},
						Spans: spans,
					},
				},
			},
		},
	}
}

func buildOTelMetrics() *colmetricspb.ExportMetricsServiceRequest {
	histPoints := make([]*metricspb.HistogramDataPoint, 16)
	numPoints := make([]*metricspb.NumberDataPoint, 32)
	for i := range histPoints {
		sum := float64(125.5 * float64(i+1))
		minV := 0.5
		maxV := 250.0
		histPoints[i] = &metricspb.HistogramDataPoint{
			Attributes: []*commonpb.KeyValue{
				{Key: "http.method", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "POST"}}},
				{Key: "http.route", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: fmt.Sprintf("/api/v1/items/%d", i)}}},
				{Key: "http.status_code", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 200}}},
			},
			StartTimeUnixNano: 1700000000000000000,
			TimeUnixNano:      1700000060000000000,
			Count:             240,
			Sum:               &sum,
			BucketCounts:      []uint64{10, 45, 90, 50, 25, 12, 5, 2, 1, 0},
			ExplicitBounds:    []float64{1, 2.5, 5, 10, 25, 50, 100, 250, 500},
			Min:               &minV,
			Max:               &maxV,
		}
	}
	for i := range numPoints {
		dp := &metricspb.NumberDataPoint{
			Attributes: []*commonpb.KeyValue{
				{Key: "cpu", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: int64(i % 8)}}},
				{Key: "state", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "user"}}},
			},
			StartTimeUnixNano: 1700000000000000000,
			TimeUnixNano:      1700000060000000000,
		}
		if i%2 == 0 {
			dp.Value = &metricspb.NumberDataPoint_AsDouble{AsDouble: 0.65 + float64(i)*0.01}
		} else {
			dp.Value = &metricspb.NumberDataPoint_AsInt{AsInt: int64(100000 + i*450)}
		}
		numPoints[i] = dp
	}
	return &colmetricspb.ExportMetricsServiceRequest{
		ResourceMetrics: []*metricspb.ResourceMetrics{
			{
				Resource: &resourcepb.Resource{
					Attributes: []*commonpb.KeyValue{
						{Key: "service.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "ingress-gateway"}}},
						{Key: "host.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "gw-node-04"}}},
					},
				},
				ScopeMetrics: []*metricspb.ScopeMetrics{
					{
						Scope: &commonpb.InstrumentationScope{Name: "otelcol/prometheusreceiver", Version: "0.112.0"},
						Metrics: []*metricspb.Metric{
							{
								Name: "http.server.duration",
								Unit: "ms",
								Data: &metricspb.Metric_Histogram{Histogram: &metricspb.Histogram{
									AggregationTemporality: metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
									DataPoints:             histPoints,
								}},
							},
							{
								Name: "system.cpu.utilization",
								Unit: "1",
								Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: numPoints}},
							},
						},
					},
				},
			},
		},
	}
}

func buildOTelLogs() *collogspb.ExportLogsServiceRequest {
	records := make([]*logspb.LogRecord, 32)
	for i := range records {
		records[i] = &logspb.LogRecord{
			TimeUnixNano:         uint64(1700000000000000000 + i*500000),
			ObservedTimeUnixNano: uint64(1700000000000100000 + i*500000),
			SeverityNumber:       logspb.SeverityNumber_SEVERITY_NUMBER_INFO,
			SeverityText:         "INFO",
			Body: &commonpb.AnyValue{Value: &commonpb.AnyValue_KvlistValue{
				KvlistValue: &commonpb.KeyValueList{
					Values: []*commonpb.KeyValue{
						{Key: "msg", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "reconciled endpoint slice successfully"}}},
						{Key: "endpoints", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: int64(12 + i)}}},
						{Key: "duration_ms", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: 3.42}}},
					},
				},
			}},
			Attributes: []*commonpb.KeyValue{
				{Key: "controller", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "endpointslice-controller"}}},
				{Key: "namespace", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "kube-system"}}},
			},
			TraceId: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, byte(i)},
			SpanId:  []byte{8, 7, 6, 5, 4, 3, 2, byte(i)},
		}
	}
	return &collogspb.ExportLogsServiceRequest{
		ResourceLogs: []*logspb.ResourceLogs{
			{
				Resource: &resourcepb.Resource{
					Attributes: []*commonpb.KeyValue{
						{Key: "service.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "kube-controller-manager"}}},
					},
				},
				ScopeLogs: []*logspb.ScopeLogs{{LogRecords: records}},
			},
		},
	}
}

func buildEtcdRangeResponse() *etcdserverpb.RangeResponse {
	kvs := make([]*mvccpb.KeyValue, 64)
	for i := range kvs {
		kvs[i] = &mvccpb.KeyValue{
			Key:            []byte(fmt.Sprintf("/registry/pods/production/payment-worker-%03d", i)),
			CreateRevision: int64(10000 + i),
			ModRevision:    int64(50000 + i*3),
			Version:        int64(12 + i%5),
			Value:          []byte(fmt.Sprintf(`{"kind":"Pod","apiVersion":"v1","metadata":{"name":"payment-worker-%03d","namespace":"production","uid":"9f8e7d6c-5b4a-%04d"},"status":{"phase":"Running","podIP":"10.244.1.%d"}}`, i, i, i+10)),
			Lease:          int64(7584930201 + i),
		}
	}
	return &etcdserverpb.RangeResponse{
		Header: &etcdserverpb.ResponseHeader{
			ClusterId: 14841639068965178418,
			MemberId:  10276657743932975437,
			Revision:  50256,
			RaftTerm:  19,
		},
		Kvs:   kvs,
		More:  false,
		Count: int64(len(kvs)),
	}
}

func buildEtcdTxnRequest() *etcdserverpb.TxnRequest {
	cmps := make([]*etcdserverpb.Compare, 16)
	ops := make([]*etcdserverpb.RequestOp, 16)
	for i := range cmps {
		key := []byte(fmt.Sprintf("/registry/leases/kube-node-lease/worker-%02d", i))
		cmps[i] = &etcdserverpb.Compare{
			Result:      etcdserverpb.Compare_EQUAL,
			Target:      etcdserverpb.Compare_MOD,
			Key:         key,
			TargetUnion: &etcdserverpb.Compare_ModRevision{ModRevision: int64(80000 + i)},
		}
		if i%2 == 0 {
			ops[i] = &etcdserverpb.RequestOp{
				Request: &etcdserverpb.RequestOp_RequestPut{
					RequestPut: &etcdserverpb.PutRequest{
						Key:   key,
						Value: []byte(fmt.Sprintf("lease-holder-worker-%02d-renew-ts-1700000000", i)),
						Lease: int64(99000 + i),
					},
				},
			}
		} else {
			ops[i] = &etcdserverpb.RequestOp{
				Request: &etcdserverpb.RequestOp_RequestRange{
					RequestRange: &etcdserverpb.RangeRequest{
						Key:   key,
						Limit: 1,
					},
				},
			}
		}
	}
	return &etcdserverpb.TxnRequest{
		Compare: cmps,
		Success: ops,
	}
}

func buildEnvoyCLA() *endpointv3.ClusterLoadAssignment {
	localities := make([]*endpointv3.LocalityLbEndpoints, 4)
	for z := range localities {
		eps := make([]*endpointv3.LbEndpoint, 12)
		for i := range eps {
			eps[i] = &endpointv3.LbEndpoint{
				HostIdentifier: &endpointv3.LbEndpoint_Endpoint{
					Endpoint: &endpointv3.Endpoint{
						Address: &corev3.Address{
							Address: &corev3.Address_SocketAddress{
								SocketAddress: &corev3.SocketAddress{
									Protocol:      corev3.SocketAddress_TCP,
									Address:       fmt.Sprintf("10.128.%d.%d", z, i+10),
									PortSpecifier: &corev3.SocketAddress_PortValue{PortValue: 8443},
								},
							},
						},
						Hostname: fmt.Sprintf("pod-%d-%02d.mesh.internal", z, i),
					},
				},
				HealthStatus: corev3.HealthStatus_HEALTHY,
				Metadata: &corev3.Metadata{
					FilterMetadata: map[string]*structpb.Struct{
						"envoy.lb": {
							Fields: map[string]*structpb.Value{
								"az":      structpb.NewStringValue(fmt.Sprintf("eu-central-1%c", 'a'+z)),
								"canary":  structpb.NewBoolValue(i == 0),
								"version": structpb.NewStringValue("v2.14.1"),
								"weight":  structpb.NewNumberValue(100),
							},
						},
					},
				},
				LoadBalancingWeight: wrapperspb.UInt32(100),
			}
		}
		localities[z] = &endpointv3.LocalityLbEndpoints{
			Locality: &corev3.Locality{
				Region:  "eu-central-1",
				Zone:    fmt.Sprintf("eu-central-1%c", 'a'+z),
				SubZone: "rack-1",
			},
			LbEndpoints:         eps,
			LoadBalancingWeight: wrapperspb.UInt32(250),
			Priority:            uint32(z / 2),
		}
	}
	return &endpointv3.ClusterLoadAssignment{
		ClusterName: "outbound|8443||payments.production.svc.cluster.local",
		Endpoints:   localities,
	}
}

func buildPrometheusMetricFamily() *dto.MetricFamily {
	mtype := dto.MetricType_HISTOGRAM
	metrics := make([]*dto.Metric, 32)
	bounds := []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0, 10.0}
	for i := range metrics {
		buckets := make([]*dto.Bucket, len(bounds))
		for bIdx, ub := range bounds {
			buckets[bIdx] = &dto.Bucket{
				CumulativeCount: u64Ptr(uint64((bIdx + 1) * (i + 5) * 12)),
				UpperBound:      f64Ptr(ub),
			}
		}
		ts := int64(1700000060000)
		metrics[i] = &dto.Metric{
			Label: []*dto.LabelPair{
				{Name: strPtr("job"), Value: strPtr("kube-apiserver")},
				{Name: strPtr("instance"), Value: strPtr(fmt.Sprintf("10.0.0.%d:6443", i+1))},
				{Name: strPtr("verb"), Value: strPtr("LIST")},
				{Name: strPtr("resource"), Value: strPtr("pods")},
			},
			Histogram: &dto.Histogram{
				SampleCount: u64Ptr(uint64((i + 5) * 150)),
				SampleSum:   f64Ptr(float64(i+1) * 42.75),
				Bucket:      buckets,
				CreatedTimestamp: &timestamppb.Timestamp{
					Seconds: 1700000000,
					Nanos:   500000,
				},
			},
			TimestampMs: &ts,
		}
	}
	return &dto.MetricFamily{
		Name:   strPtr("apiserver_request_duration_seconds"),
		Help:   strPtr("Response latency distribution in seconds for each verb, dry run value, group, version, resource, subresource, scope and component."),
		Type:   &mtype,
		Metric: metrics,
	}
}

func buildDeepGraph(depth, fanout int, idPrefix string) *gen.GraphNode {
	n := &gen.GraphNode{
		Id:       idPrefix,
		Revision: uint64(len(idPrefix)*17 + depth),
		Kind:     gen.StatusKind(depth%3 + 1),
		Labels: map[string]string{
			"tier":  fmt.Sprintf("L%d", depth),
			"owner": "platform-mesh",
		},
		Weights: []float64{0.25, 0.5, 0.75, 1.0},
	}
	switch depth % 3 {
	case 0:
		n.NodeVal = &gen.GraphNode_StrVal{StrVal: "leaf-config-" + idPrefix}
	case 1:
		n.NodeVal = &gen.GraphNode_IntVal{IntVal: int64(depth * 1024)}
	case 2:
		n.NodeVal = &gen.GraphNode_PointVal{PointVal: &gen.MetricPoint{TsNano: 1700000000123, MetricName: "node_load", Val: 1.42, Flags: 4}}
	}
	if depth <= 0 {
		return n
	}
	n.Children = make(map[string]*gen.GraphNode, fanout)
	n.Edges = make([]*gen.GraphNode, fanout)
	for i := 0; i < fanout; i++ {
		childKey := fmt.Sprintf("c%d", i)
		child := buildDeepGraph(depth-1, fanout, fmt.Sprintf("%s.%d", idPrefix, i))
		n.Children[childKey] = child
		n.Edges[i] = &gen.GraphNode{
			Id:       fmt.Sprintf("edge-%s-%d", idPrefix, i),
			Revision: uint64(i + 1),
			NodeVal:  &gen.GraphNode_NumVal{NumVal: float64(i) * 0.125},
		}
	}
	return n
}

type cncfCase struct {
	name string
	msg  proto.Message
	newF func() proto.Message
}

var (
	cncfCases []cncfCase
	envoyMsg  *endpointv3.ClusterLoadAssignment
	envoyWire []byte

	wideMsgs  []*gen.MegaWide256
	wideWires [][]byte

	p2Msgs  []*gen.Proto2Wide128
	p2Wires [][]byte

	graphMsg  *gen.GraphNode
	graphWire []byte

	polyMsgs      []gen.VTBenchMessage
	polyFactories []func() gen.VTBenchMessage
	polyWires     [][]byte
	polyOrder     []int

	sinkBytes []byte
	sinkMsg   proto.Message
)

func init() {
	envoyMsg = buildEnvoyCLA()
	var err error
	envoyWire, err = proto.Marshal(envoyMsg)
	if err != nil {
		panic(err)
	}

	cncfCases = []cncfCase{
		{"OTelTraces", buildOTelTraces(), func() proto.Message { return &coltracepb.ExportTraceServiceRequest{} }},
		{"OTelMetrics", buildOTelMetrics(), func() proto.Message { return &colmetricspb.ExportMetricsServiceRequest{} }},
		{"OTelLogs", buildOTelLogs(), func() proto.Message { return &collogspb.ExportLogsServiceRequest{} }},
		{"EtcdRangeResp", buildEtcdRangeResponse(), func() proto.Message { return &etcdserverpb.RangeResponse{} }},
		{"EtcdTxnReq", buildEtcdTxnRequest(), func() proto.Message { return &etcdserverpb.TxnRequest{} }},
		{"EnvoyCLA", envoyMsg, func() proto.Message { return &endpointv3.ClusterLoadAssignment{} }},
		{"PromMetricFamily", buildPrometheusMetricFamily(), func() proto.Message { return &dto.MetricFamily{} }},
	}

	// Verify roundtrip equality on every CNCF workload.
	for _, tc := range cncfCases {
		b, err := proto.Marshal(tc.msg)
		if err != nil {
			panic(fmt.Sprintf("%s marshal: %v", tc.name, err))
		}
		dst := tc.newF()
		if err := proto.Unmarshal(b, dst); err != nil {
			panic(fmt.Sprintf("%s unmarshal: %v", tc.name, err))
		}
		if !proto.Equal(tc.msg, dst) {
			panic(fmt.Sprintf("%s roundtrip mismatch", tc.name))
		}
	}

	wideMsgs = gen.BuildMegaWideSamples(64)
	wideWires = make([][]byte, len(wideMsgs))
	for i, m := range wideMsgs {
		b, err := proto.Marshal(m)
		if err != nil {
			panic(err)
		}
		wideWires[i] = b
		var dst gen.MegaWide256
		if err := proto.Unmarshal(b, &dst); err != nil || !proto.Equal(m, &dst) {
			panic("MegaWide256 roundtrip mismatch")
		}
	}

	p2Msgs = gen.BuildProto2WideSamples(64)
	p2Wires = make([][]byte, len(p2Msgs))
	for i, m := range p2Msgs {
		b, err := proto.Marshal(m)
		if err != nil {
			panic(err)
		}
		p2Wires[i] = b
		var dst gen.Proto2Wide128
		if err := proto.Unmarshal(b, &dst); err != nil || !proto.Equal(m, &dst) {
			panic("Proto2Wide128 roundtrip mismatch")
		}
	}

	graphMsg = buildDeepGraph(4, 3, "root") // 1 + 3 + 9 + 27 + 81 = 121 map nodes + 120 edge nodes = 241 GraphNodes
	graphWire, err = proto.Marshal(graphMsg)
	if err != nil {
		panic(err)
	}
	var graphDst gen.GraphNode
	if err := proto.Unmarshal(graphWire, &graphDst); err != nil || !proto.Equal(graphMsg, &graphDst) {
		panic("GraphNode roundtrip mismatch")
	}

	// 2,048 distinct message instances across 256 schemas (~1.5-2 MiB live heap + wire data)
	// visited in shuffled order to thrash L1i (48 KiB), L1d (32 KiB), and L2 (1 MiB).
	const totalPoly = 2048
	polyMsgs, polyFactories = gen.BuildPolyWorkingSet(totalPoly)
	polyWires = make([][]byte, totalPoly)
	for i, m := range polyMsgs {
		b, err := proto.Marshal(m)
		if err != nil {
			panic(err)
		}
		polyWires[i] = b
		if i < 4 {
			dst := polyFactories[i]()
			if err := proto.Unmarshal(b, dst); err != nil || !proto.Equal(m, dst) {
				panic("Poly roundtrip mismatch")
			}
		}
	}
	rng := rand.New(rand.NewSource(1337))
	polyOrder = rng.Perm(totalPoly)
}

func TestRoundtripAll(t *testing.T) {
	t.Logf("EnvoyCLA wire=%d B, GraphNode wire=%d B, MegaWide[0] wire=%d B, Proto2Wide[0] wire=%d B, Poly[0] wire=%d B",
		len(envoyWire), len(graphWire), len(wideWires[0]), len(p2Wires[0]), len(polyWires[0]))
	for _, tc := range cncfCases {
		b, err := proto.Marshal(tc.msg)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("CNCF/%s wire=%d B", tc.name, len(b))
	}
}

func BenchmarkCNCFMarshal(b *testing.B) {
	for _, tc := range cncfCases {
		wire, _ := proto.Marshal(tc.msg)
		b.Run(tc.name+"/protobuf", func(b *testing.B) {
			b.SetBytes(int64(len(wire)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				out, err := proto.Marshal(tc.msg)
				if err != nil {
					b.Fatal(err)
				}
				sinkBytes = out
			}
		})
		if tc.name == "EnvoyCLA" {
			b.Run("EnvoyCLA/vtprotobuf_strict", func(b *testing.B) {
				b.SetBytes(int64(len(envoyWire)))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					out, err := envoyMsg.MarshalVTStrict()
					if err != nil {
						b.Fatal(err)
					}
					sinkBytes = out
				}
			})
		}
	}
}

func BenchmarkCNCFUnmarshal(b *testing.B) {
	for _, tc := range cncfCases {
		wire, _ := proto.Marshal(tc.msg)
		b.Run(tc.name+"/protobuf", func(b *testing.B) {
			b.SetBytes(int64(len(wire)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				dst := tc.newF()
				if err := proto.Unmarshal(wire, dst); err != nil {
					b.Fatal(err)
				}
				sinkMsg = dst
			}
		})
	}
}

func BenchmarkL1ThrashMarshal(b *testing.B) {
	b.Run("MegaWide256/protobuf", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			out, err := proto.Marshal(wideMsgs[i&63])
			if err != nil {
				b.Fatal(err)
			}
			sinkBytes = out
		}
	})
	b.Run("MegaWide256/vtprotobuf", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			out, err := wideMsgs[i&63].MarshalVT()
			if err != nil {
				b.Fatal(err)
			}
			sinkBytes = out
		}
	})
	b.Run("Proto2Wide128/protobuf", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			out, err := proto.Marshal(p2Msgs[i&63])
			if err != nil {
				b.Fatal(err)
			}
			sinkBytes = out
		}
	})
	b.Run("Proto2Wide128/vtprotobuf", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			out, err := p2Msgs[i&63].MarshalVT()
			if err != nil {
				b.Fatal(err)
			}
			sinkBytes = out
		}
	})
	b.Run("DeepGraph/protobuf", func(b *testing.B) {
		b.SetBytes(int64(len(graphWire)))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			out, err := proto.Marshal(graphMsg)
			if err != nil {
				b.Fatal(err)
			}
			sinkBytes = out
		}
	})
	b.Run("DeepGraph/vtprotobuf", func(b *testing.B) {
		b.SetBytes(int64(len(graphWire)))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			out, err := graphMsg.MarshalVT()
			if err != nil {
				b.Fatal(err)
			}
			sinkBytes = out
		}
	})
	b.Run("Poly256Types_2048Set/protobuf", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			idx := polyOrder[i&2047]
			out, err := proto.Marshal(polyMsgs[idx])
			if err != nil {
				b.Fatal(err)
			}
			sinkBytes = out
		}
	})
	b.Run("Poly256Types_2048Set/vtprotobuf", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			idx := polyOrder[i&2047]
			out, err := polyMsgs[idx].MarshalVT()
			if err != nil {
				b.Fatal(err)
			}
			sinkBytes = out
		}
	})
}

func BenchmarkL1ThrashUnmarshal(b *testing.B) {
	b.Run("MegaWide256/protobuf", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			dst := &gen.MegaWide256{}
			if err := proto.Unmarshal(wideWires[i&63], dst); err != nil {
				b.Fatal(err)
			}
			sinkMsg = dst
		}
	})
	b.Run("MegaWide256/vtprotobuf", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			dst := &gen.MegaWide256{}
			if err := dst.UnmarshalVT(wideWires[i&63]); err != nil {
				b.Fatal(err)
			}
			sinkMsg = dst
		}
	})
	b.Run("Proto2Wide128/protobuf", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			dst := &gen.Proto2Wide128{}
			if err := proto.Unmarshal(p2Wires[i&63], dst); err != nil {
				b.Fatal(err)
			}
			sinkMsg = dst
		}
	})
	b.Run("Proto2Wide128/vtprotobuf", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			dst := &gen.Proto2Wide128{}
			if err := dst.UnmarshalVT(p2Wires[i&63]); err != nil {
				b.Fatal(err)
			}
			sinkMsg = dst
		}
	})
	b.Run("DeepGraph/protobuf", func(b *testing.B) {
		b.SetBytes(int64(len(graphWire)))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			dst := &gen.GraphNode{}
			if err := proto.Unmarshal(graphWire, dst); err != nil {
				b.Fatal(err)
			}
			sinkMsg = dst
		}
	})
	b.Run("DeepGraph/vtprotobuf", func(b *testing.B) {
		b.SetBytes(int64(len(graphWire)))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			dst := &gen.GraphNode{}
			if err := dst.UnmarshalVT(graphWire); err != nil {
				b.Fatal(err)
			}
			sinkMsg = dst
		}
	})
	b.Run("Poly256Types_2048Set/protobuf", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			idx := polyOrder[i&2047]
			dst := polyFactories[idx]()
			if err := proto.Unmarshal(polyWires[idx], dst); err != nil {
				b.Fatal(err)
			}
			sinkMsg = dst
		}
	})
	b.Run("Poly256Types_2048Set/vtprotobuf", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			idx := polyOrder[i&2047]
			dst := polyFactories[idx]()
			if err := dst.UnmarshalVT(polyWires[idx]); err != nil {
				b.Fatal(err)
			}
			sinkMsg = dst
		}
	})
}
