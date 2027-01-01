package controllers

import (
	"testing"

	"github.com/infinispan/infinispan-operator/api/v2alpha1"
	"github.com/infinispan/infinispan-operator/controllers/constants"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type listenerGenerationCase struct {
	name              string
	annotation        *string
	generation        int64
	reconcileOnServer bool
	staleMarker       bool
}

func listenerGenerationCases() []listenerGenerationCase {
	str := func(s string) *string { return &s }
	return []listenerGenerationCase{
		{name: "no annotation", generation: 1, reconcileOnServer: true},
		{name: "spec updated by the ConfigListener", annotation: str("2"), generation: 2, reconcileOnServer: false},
		{name: "spec updated by a user after the ConfigListener", annotation: str("2"), generation: 3, reconcileOnServer: true},
		// metadata.generation restarts at 1 when the resource is re-created (e.g. Velero restore, GitOps re-sync),
		// while the annotation written for the previous object is preserved
		{name: "resource re-created with listener annotation", annotation: str("2"), generation: 1, reconcileOnServer: true, staleMarker: true},
		{name: "resource re-created after several listener updates", annotation: str("5"), generation: 1, reconcileOnServer: true, staleMarker: true},
		{name: "invalid annotation", annotation: str("foo"), generation: 1, reconcileOnServer: true},
	}
}

func (c listenerGenerationCase) objectMeta() metav1.ObjectMeta {
	meta := metav1.ObjectMeta{Name: "example", Generation: c.generation}
	if c.annotation != nil {
		meta.Annotations = map[string]string{constants.ListenerAnnotationGeneration: *c.annotation}
	}
	return meta
}

func TestCacheReconcileOnServer(t *testing.T) {
	for _, tt := range listenerGenerationCases() {
		t.Run(tt.name, func(t *testing.T) {
			r := &cacheRequest{cache: &v2alpha1.Cache{ObjectMeta: tt.objectMeta()}}
			assert.Equal(t, tt.reconcileOnServer, r.reconcileOnServer())
		})
	}
}

func TestSchemaReconcileOnServer(t *testing.T) {
	for _, tt := range listenerGenerationCases() {
		t.Run(tt.name, func(t *testing.T) {
			r := &schemaRequest{schema: &v2alpha1.Schema{ObjectMeta: tt.objectMeta()}}
			assert.Equal(t, tt.reconcileOnServer, r.reconcileOnServer())
		})
	}
}

func TestHasStaleListenerGeneration(t *testing.T) {
	for _, tt := range listenerGenerationCases() {
		t.Run(tt.name, func(t *testing.T) {
			cache := &v2alpha1.Cache{ObjectMeta: tt.objectMeta()}
			assert.Equal(t, tt.staleMarker, hasStaleListenerGeneration(cache))
		})
	}
}
