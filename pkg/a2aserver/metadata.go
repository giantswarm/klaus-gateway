package a2aserver

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aext"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
)

// mcpMetadataKey is the MCP _meta key syntax: an optional prefix of
// dot-separated labels and a slash, then a name.
var mcpMetadataKey = regexp.MustCompile(`^([A-Za-z]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z]([A-Za-z0-9-]*[A-Za-z0-9])?)*/)?([A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?)?$`)

// transportMetadataKeys are unprefixed _meta keys the MCP and W3C trace
// context transports set themselves.
var transportMetadataKeys = map[string]bool{"progressToken": true, "traceparent": true, "tracestate": true, "baggage": true}

type mcpRequestMetadataInterceptor struct {
	a2asrv.PassthroughCallInterceptor
}

// Before validates the metadata of every request that carries it: the server
// propagator forwards it, whichever method the request is for.
func (*mcpRequestMetadataInterceptor) Before(ctx context.Context, _ *a2asrv.CallContext, request *a2asrv.Request) (context.Context, any, error) {
	var metadata map[string]any
	switch payload := request.Payload.(type) {
	case *a2a.SendMessageRequest:
		if payload != nil {
			metadata = payload.Metadata
		}
	case *a2a.CancelTaskRequest:
		if payload != nil {
			metadata = payload.Metadata
		}
	}
	return ctx, nil, validateMCPRequestMetadata(metadata)
}

func validateMCPRequestMetadata(values map[string]any) error {
	for key := range values {
		switch {
		case key == "" || !mcpMetadataKey.MatchString(key):
			return fmt.Errorf("%w: invalid MCP metadata key %q", a2a.ErrInvalidParams, key)
		case transportMetadataKeys[key], reservedMCPPrefix(key):
			return fmt.Errorf("%w: MCP metadata key %q is reserved for MCP and its transport", a2a.ErrInvalidParams, key)
		}
	}
	return nil
}

// reservedMCPPrefix reports a key whose prefix has modelcontextprotocol or
// mcp as its second label, in any case, which MCP reserves (basic, "_meta").
func reservedMCPPrefix(key string) bool {
	prefix, _, ok := strings.Cut(key, "/")
	if !ok {
		return false
	}
	labels := strings.Split(prefix, ".")
	return len(labels) > 1 && (strings.EqualFold(labels[1], "modelcontextprotocol") || strings.EqualFold(labels[1], "mcp"))
}

// clientExtensionsInterceptor marks every call as made for the A2A client,
// so the agent is asked for the client's extensions only.
type clientExtensionsInterceptor struct {
	a2asrv.PassthroughCallInterceptor
}

func (*clientExtensionsInterceptor) Before(ctx context.Context, _ *a2asrv.CallContext, _ *a2asrv.Request) (context.Context, any, error) {
	return pkga2a.WithClientExtensions(ctx), nil, nil
}

// NewRequestHandler validates request metadata and propagates it with the
// extensions the caller requests (A2A-Extensions), and only those, to the
// agent.
func NewRequestHandler(handler *Handler) a2asrv.RequestHandler {
	return newRequestHandler(handler)
}

// newRequestHandler is NewRequestHandler with first run before its own
// interceptors.
func newRequestHandler(handler *Handler, first ...a2asrv.CallInterceptor) a2asrv.RequestHandler {
	interceptors := append(first, &clientExtensionsInterceptor{}, &mcpRequestMetadataInterceptor{}, a2aext.NewServerPropagator(&a2aext.ServerPropagatorConfig{
		MetadataPredicate: func(context.Context, string) bool { return true },
		HeaderPredicate:   func(_ context.Context, key string) bool { return strings.EqualFold(key, a2a.SvcParamExtensions) },
	}))
	return &a2asrv.InterceptedHandler{
		Handler:      handler,
		Interceptors: interceptors,
		Logger:       handler.Logger,
	}
}
