package context

import (
	"fmt"
	"reflect"

	pipeline "github.com/infinispan/infinispan-operator/pkg/reconcile/pipeline/infinispan"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	k8sctrlutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type resources struct {
	*contextImpl
}

func (c *contextImpl) Resources() pipeline.Resources {
	return &resources{c}
}

func (r resources) Create(obj client.Object, setControllerRef bool, opts ...func(config *pipeline.ResourcesConfig)) error {
	if setControllerRef {
		if err := r.SetControllerReference(obj); err != nil {
			return err
		}
	}
	err := r.Client.Create(r.ctx, obj)
	if err == nil {
		r.logResourceOp(obj, "Created resource", opts...)
	}
	return r.createOrMutateErr(err, opts...)
}

func (r resources) CreateOrUpdate(obj client.Object, setControllerRef bool, mutate func() error, opts ...func(config *pipeline.ResourcesConfig)) (pipeline.OperationResult, error) {
	res, err := k8sctrlutil.CreateOrUpdate(r.ctx, r.Client, obj, func() error {
		if mutate != nil {
			if err := mutate(); err != nil {
				return err
			}
		}
		if setControllerRef {
			return r.SetControllerReference(obj)
		}
		return nil
	})
	result := pipeline.OperationResult(res)
	if err == nil {
		r.logOperationResult(obj, result, opts...)
	}
	return result, r.createOrMutateErr(err, opts...)
}

func (r resources) CreateOrPatch(obj client.Object, setControllerRef bool, mutate func() error, opts ...func(config *pipeline.ResourcesConfig)) (pipeline.OperationResult, error) {
	res, err := k8sctrlutil.CreateOrPatch(r.ctx, r.Client, obj, func() error {
		if mutate != nil {
			if err := mutate(); err != nil {
				return err
			}
		}
		if setControllerRef {
			return r.SetControllerReference(obj)
		}
		return nil
	})
	result := pipeline.OperationResult(res)
	if err == nil {
		r.logOperationResult(obj, result, opts...)
	}
	return result, r.createOrMutateErr(err, opts...)
}

func (r resources) createOrMutateErr(err error, opts ...func(config *pipeline.ResourcesConfig)) error {
	if err != nil {
		config := resourcesConfig(opts...)
		isNotFound := errors.IsNotFound(err)
		if isNotFound && config.IgnoreNotFound {
			return nil
		}

		if config.RetryOnErr {
			r.Requeue(err)
		}
		return err
	}
	return nil
}

func (r resources) Delete(name string, obj client.Object, opts ...func(config *pipeline.ResourcesConfig)) error {
	obj.SetName(name)
	obj.SetNamespace(r.infinispan.Namespace)
	err := r.Client.Delete(r.ctx, obj)
	// A nil error means the resource actually existed and was deleted. NotFound (ignored below) means there was
	// nothing to delete, so we deliberately don't log a no-op as if a deletion occurred.
	if err == nil {
		r.logResourceOp(obj, "Deleted resource", opts...)
	}
	return r.createOrMutateErr(err, append(opts, pipeline.IgnoreNotFound)...)
}

func (r resources) List(set map[string]string, list client.ObjectList, opts ...func(config *pipeline.ResourcesConfig)) error {
	labelSelector := labels.SelectorFromSet(set)
	listOps := &client.ListOptions{Namespace: r.infinispan.Namespace, LabelSelector: labelSelector}
	config := resourcesConfig(opts...)
	err := r.Client.List(r.ctx, list, listOps)
	if err != nil && config.RetryOnErr {
		r.Requeue(err)
	}
	return err
}

func (r resources) Load(name string, obj client.Object, opts ...func(config *pipeline.ResourcesConfig)) error {
	obj.SetName(name)
	obj.SetNamespace(r.infinispan.Namespace)

	loadFn := func() error {
		return r.Client.Get(r.ctx, types.NamespacedName{Namespace: r.infinispan.Namespace, Name: name}, obj)
	}
	return r.load(name, obj, loadFn, opts...)
}

func (r resources) LoadGlobal(name string, obj client.Object, opts ...func(config *pipeline.ResourcesConfig)) error {
	loadFn := func() error {
		return r.Client.Get(r.ctx, types.NamespacedName{Name: name}, obj)
	}
	return r.load(name, obj, loadFn, opts...)
}

func (r resources) load(name string, obj client.Object, load func() error, opts ...func(config *pipeline.ResourcesConfig)) error {
	config := resourcesConfig(opts...)
	handleErr := func(err error) error {
		if err == nil {
			return nil
		}

		isNotFound := errors.IsNotFound(err)
		if isNotFound && config.IgnoreNotFound {
			return nil
		}

		if config.RetryOnErr {
			// Set NotFound errors to nil so that the Operator logs are not populated with unuseful NotFound stacktraces
			r.Requeue(client.IgnoreNotFound(err))
		}

		if isNotFound && !config.SkipEventRec {
			kind := reflect.TypeOf(obj).Elem().Name()
			r.Log().V(1).Info("Resource not ready", "kind", kind, "resource", name)
			r.EventRecorder().Event(r.infinispan, corev1.EventTypeNormal, "ResourceNotReady",
				fmt.Sprintf("%s resource '%s' not ready", kind, name))
		}
		return err
	}

	gvk, err := apiutil.GVKForObject(obj, r.scheme)
	if err != nil {
		return fmt.Errorf("unable to get the GVK for object: %w", err)
	}
	key := fmt.Sprintf("%s.%s", name, gvk)

	if !config.InvalidateCache {
		if storedObj, ok := r.resources[key]; ok {
			// Reflection trickery so that the passed obj reference is updated to the stored pointer
			reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(storedObj).Elem())
			return nil
		}
	}
	if err := load(); err != nil {
		return handleErr(err)
	}
	r.resources[key] = obj
	return nil
}

func (r resources) SetControllerReference(controlled metav1.Object) error {
	return k8sctrlutil.SetControllerReference(r.infinispan, controlled, r.scheme)
}

func (r resources) Update(obj client.Object, opts ...func(config *pipeline.ResourcesConfig)) error {
	err := r.Client.Update(r.ctx, obj)
	return r.createOrMutateErr(err, opts...)
}

func resourcesConfig(opts ...func(config *pipeline.ResourcesConfig)) *pipeline.ResourcesConfig {
	config := &pipeline.ResourcesConfig{}
	for _, opt := range opts {
		opt(config)
	}
	return config
}

// logOperationResult emits a uniform log line for the outcome of a CreateOrUpdate/CreateOrPatch call.
// Unchanged results are not logged.
func (r resources) logOperationResult(obj client.Object, result pipeline.OperationResult, opts ...func(config *pipeline.ResourcesConfig)) {
	switch result {
	case pipeline.OperationResultCreated:
		r.logResourceOp(obj, "Created resource", opts...)
	case pipeline.OperationResultUpdated, pipeline.OperationResultUpdatedStatus, pipeline.OperationResultUpdatedStatusOnly:
		r.logResourceOp(obj, "Updated resource", opts...)
	}
}

// logResourceOp emits a uniform V(1) log line for a resource mutation, tagged with the resource kind and
// name. Call sites that emit their own, more descriptive, message should pass pipeline.SkipLog.
func (r resources) logResourceOp(obj client.Object, msg string, opts ...func(config *pipeline.ResourcesConfig)) {
	if resourcesConfig(opts...).SkipLog {
		return
	}
	// Use "resource" rather than "name" for the resource name: log.FromContext already injects a "name" field
	// (the reconcile request name).
	r.Log().V(1).Info(msg, "kind", resourceKind(obj), "resource", obj.GetName())
}

// resourceKind returns the Go type name of the object (e.g. "Service", "ConfigMap"), which matches the
// Kubernetes Kind for the resources provisioned by the Operator and avoids relying on TypeMeta being set.
func resourceKind(obj client.Object) string {
	t := reflect.TypeOf(obj)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.Name()
}
