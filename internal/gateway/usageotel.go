package gateway

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// UsageMeterScope is the instrumentation scope the usage instruments are created under.
const UsageMeterScope = "github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway/usage"

// The OTLP usage instrument names.
// They sit under gpuaas.usage rather than gpuaas.gateway.usage because a collector that converts them for Prometheus
// would otherwise produce gpuaas_gateway_usage_requests_total, the name the scraped series already holds, and a
// backend receiving both would add the two together.
const (
	UsageRequestsMetric     = "gpuaas.usage.requests"
	UsageInputTokensMetric  = "gpuaas.usage.input_tokens"
	UsageOutputTokensMetric = "gpuaas.usage.output_tokens"
)

// UsageAttributeKeys is every attribute key a usage data point carries, in no particular order.
// The SDK adds otel.metric.overflow to the one data point it folds series into past its cardinality limit, and that is
// the only data point with any other key.
var UsageAttributeKeys = []attribute.Key{"tenant", "model", "outcome", "accuracy"}

// UsageMeter exports the usage ledger's records as OpenTelemetry counters.
// A nil UsageMeter exports nothing, which is what a gateway without --usage-otlp-endpoint runs with.
type UsageMeter struct {
	requests, input, output metric.Int64Counter
}

// NewUsageMeter creates the usage instruments on mp.
// It takes the provider rather than reading the global one, so turning usage export on never turns on whatever else
// in the process records to the global provider.
func NewUsageMeter(mp metric.MeterProvider) (*UsageMeter, error) {
	m := mp.Meter(UsageMeterScope)
	requests, err := m.Int64Counter(UsageRequestsMetric, metric.WithUnit("{request}"),
		metric.WithDescription("Requests inserted into the usage ledger, by tenant, model, outcome and accuracy."))
	if err != nil {
		return nil, err
	}
	input, err := m.Int64Counter(UsageInputTokensMetric, metric.WithUnit("{token}"),
		metric.WithDescription("Engine-counted input tokens of the records inserted into the usage ledger."))
	if err != nil {
		return nil, err
	}
	output, err := m.Int64Counter(UsageOutputTokensMetric, metric.WithUnit("{token}"),
		metric.WithDescription("Engine-counted output tokens of the records inserted into the usage ledger."))
	if err != nil {
		return nil, err
	}
	return &UsageMeter{requests: requests, input: input, output: output}, nil
}

// observe adds one inserted record to the counters.
// The token counters are moved only by a positive count, as the Prometheus series are, so a refused or estimated
// record adds a request and no token series.
func (m *UsageMeter) observe(r usage.Record) {
	if m == nil {
		return
	}
	set := metric.WithAttributeSet(attribute.NewSet(
		attribute.String("tenant", r.Tenant),
		attribute.String("model", labelModel(r)),
		attribute.String("outcome", r.Outcome),
		attribute.String("accuracy", r.Accuracy),
	))
	// The record is already in the ledger, so nothing about this request can be cancelled any more.
	ctx := context.Background()
	m.requests.Add(ctx, 1, set)
	if r.InputTokens > 0 {
		m.input.Add(ctx, r.InputTokens, set)
	}
	if r.OutputTokens > 0 {
		m.output.Add(ctx, r.OutputTokens, set)
	}
}

// labelModel is the model a usage series is labelled by.
// A refused request's model is whatever its body named, and labelling by it would let a caller mint series at will.
// A request that reached a backend named a model an InferenceDeployment serves, so those values are as many as the
// deployments are.
func labelModel(r usage.Record) string {
	if r.Outcome == usage.OutcomeRefused {
		return ""
	}
	return r.Model
}
