package praxis

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// uncachedGetClient keeps CreateOrUpdate's GET off metadata-only or
// label-scoped informers (such as ConfigMap, Deployment, and Service),
// including in managers that omit ClientOptions. Writes use the supplied client.
type uncachedGetClient struct {
	client.Client
	reader client.Reader
}

func (c uncachedGetClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.reader.Get(ctx, key, obj, opts...)
}
