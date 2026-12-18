package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"

	"github.com/go-logr/logr"
	"github.com/iancoleman/strcase"
	v1 "github.com/infinispan/infinispan-operator/api/v1"
	"github.com/infinispan/infinispan-operator/api/v2alpha1"
	"github.com/infinispan/infinispan-operator/controllers/constants"
	"github.com/infinispan/infinispan-operator/pkg/infinispan/client/api"
	"github.com/infinispan/infinispan-operator/pkg/infinispan/version"
	kube "github.com/infinispan/infinispan-operator/pkg/kubernetes"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// SchemaReconciler reconciles a Schema object
type SchemaReconciler struct {
	client.Client
	scheme         *runtime.Scheme
	kubernetes     *kube.Kubernetes
	eventRec       record.EventRecorder
	versionManager *version.Manager
}

type SchemaListener struct {
	// The Infinispan cluster to listen to in the configured namespace
	Infinispan     *v1.Infinispan
	Ctx            context.Context
	Kubernetes     *kube.Kubernetes
	Log            *zap.SugaredLogger
	VersionManager *version.Manager
}

type schemaRequest struct {
	*SchemaReconciler
	ctx        context.Context
	schema     *v2alpha1.Schema
	infinispan *v1.Infinispan
	ispnClient api.Infinispan
	logger     logr.Logger
}

// SetupWithManager sets up the controller with the Manager.
func (r *SchemaReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) (err error) {
	setupLog := ctrl.Log.WithName("controllers").WithName("Schema")

	r.Client = mgr.GetClient()
	r.scheme = mgr.GetScheme()
	r.kubernetes = kube.NewKubernetesFromController(mgr)
	r.eventRec = mgr.GetEventRecorderFor("schema-controller")

	r.versionManager, err = version.ManagerFromEnv(v1.OperatorOperandVersionEnvVarName)
	if err != nil {
		return
	}

	if err = mgr.GetFieldIndexer().IndexField(ctx, &v2alpha1.Schema{}, "spec.clusterName", func(obj client.Object) []string {
		return []string{obj.(*v2alpha1.Schema).Spec.ClusterName}
	}); err != nil {
		return
	}

	builder := ctrl.NewControllerManagedBy(mgr).For(&v2alpha1.Schema{})
	builder.Watches(
		&v1.Infinispan{},
		handler.EnqueueRequestsFromMapFunc(
			func(watchCtx context.Context, a client.Object) []reconcile.Request {
				i := a.(*v1.Infinispan)
				// Only enqueue requests once an Infinispan CR has the WellFormed condition or it has been deleted
				if !i.HasCondition(v1.ConditionWellFormed) || !a.GetDeletionTimestamp().IsZero() {
					return nil
				}

				var requests []reconcile.Request
				schemaList := &v2alpha1.SchemaList{}
				if err := r.kubernetes.ResourcesListByField(a.GetNamespace(), "spec.clusterName", a.GetName(), schemaList, watchCtx); err != nil {
					setupLog.Error(err, "watches failed to list Schema CRs")
				}

				for _, item := range schemaList.Items {
					requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: item.GetNamespace(), Name: item.GetName()}})
				}
				return requests
			}),
	)
	builder.Watches(
		&v2alpha1.Cache{},
		handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, a client.Object) []reconcile.Request {
				cache := a.(*v2alpha1.Cache)
				var requests []reconcile.Request
				for _, ref := range cache.Spec.SchemaRefs {
					requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: cache.Namespace, Name: ref.Name}})
				}
				return requests
			}),
	)
	return builder.Complete(r)
}

// +kubebuilder:rbac:groups=infinispan.org,namespace=infinispan-operator-system,resources=schemas;schemas/status;schemas/finalizers,verbs=get;list;watch;create;update;patch;delete

func (r *SchemaReconciler) Reconcile(ctx context.Context, request ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Fetch the Schema instance
	instance := &v2alpha1.Schema{}
	if err := r.Get(ctx, request.NamespacedName, instance); err != nil {
		if errors.IsNotFound(err) {
			// Requested Schema does not exist. Nothing to do.
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	infinispan := &v1.Infinispan{}
	s := &schemaRequest{
		SchemaReconciler: r,
		ctx:              ctx,
		schema:           instance,
		infinispan:       infinispan,
		logger:           logger,
	}

	// Schema has been removed from the cluster and ConfigListener marked the Schema CR for removal
	if s.markedForDeletion() {
		logger.V(1).Info("Removing Schema CR marked for deletion by ConfigListener")
		if err := s.removeFinalizer(); err != nil {
			if errors.IsNotFound(err) {
				logger.V(1).Info("Schema CR already deleted")
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, err
		}
		if err := s.kubernetes.Client.Delete(ctx, instance); err != nil {
			if errors.IsNotFound(err) {
				logger.V(1).Info("Schema CR already deleted")
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, err
		}
		logger.Info("Removed Schema CR")
		return ctrl.Result{}, nil
	}

	crDeleted := instance.GetDeletionTimestamp() != nil

	if !crDeleted {
		if paused, err := HandleReconciliationPause(ctx, instance, r.Client, r.eventRec, logger); err != nil || paused {
			return ctrl.Result{}, err
		}
	}

	// Fetch the Infinispan cluster
	if err := r.Get(ctx, types.NamespacedName{Namespace: instance.Namespace, Name: instance.Spec.ClusterName}, infinispan); err != nil {
		if errors.IsNotFound(err) {
			logger.V(1).Info("Infinispan not found", "cluster", infinispan.Name)
			// Target cluster does not exist, remove the finalizer preventing schema removal and set the ready condition to false
			if crDeleted {
				return ctrl.Result{}, s.removeFinalizer()
			}
			return ctrl.Result{}, s.update(func() error {
				msg := fmt.Sprintf("Target Infinispan cluster %s not found", infinispan.Name)
				instance.SetCondition(v2alpha1.ConditionReady, metav1.ConditionFalse, msg)
				return nil
			})
		}
		return ctrl.Result{}, err
	}

	// Cluster must be well formed
	if !infinispan.IsWellFormed() {
		logger.Info("Infinispan cluster is not well formed", "cluster", infinispan.Name)
		return ctrl.Result{}, nil
	}

	// Bidirectional sync requires operand >= 16.1 and ConfigListener enabled
	operand, err := r.versionManager.WithRef(infinispan.Spec.Version)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("resolve operand version: %w", err)
	}
	bidirectionalSync := operand.UpstreamVersion.GTE(constants.MinVersionSchemaReconciliation) && infinispan.IsConfigListenerEnabled()
	if !bidirectionalSync {
		var msg string
		if !operand.UpstreamVersion.GTE(constants.MinVersionSchemaReconciliation) {
			msg = fmt.Sprintf("Bidirectional sync requires Infinispan >= %s, current version is %s. Schema changes on the server will not be detected.",
				constants.MinVersionSchemaReconciliation, operand.UpstreamVersion)
		} else {
			msg = "Bidirectional sync requires the ConfigListener to be enabled. Schema changes on the server will not be detected."
		}
		if err := s.update(func() error {
			instance.SetCondition(v2alpha1.ConditionBidirectionalSync, metav1.ConditionFalse, msg)
			return nil
		}); err != nil {
			return ctrl.Result{}, err
		}
	}

	ispnClient, err := NewInfinispan(ctx, infinispan, r.versionManager, r.kubernetes)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("create Infinispan client: %w", err)
	}
	s.ispnClient = ispnClient

	if crDeleted {
		if controllerutil.ContainsFinalizer(instance, constants.InfinispanFinalizer) {
			// Check if any Cache CRs reference this Schema
			referencingCaches, err := s.findReferencingCaches()
			if err != nil {
				return ctrl.Result{}, err
			}
			if len(referencingCaches) > 0 {
				logger.V(1).Info("Skipping removal, schema still referenced by Cache CRs", "referencingCaches", referencingCaches)

				msg := fmt.Sprintf("Schema is referenced by Cache CRs: %s", referencingCaches)
				return ctrl.Result{}, s.update(func() error {
					instance.SetCondition(v2alpha1.ConditionReady, metav1.ConditionFalse, msg)
					return nil
				})
			}

			schemaName := instance.GetSchemaName()
			if err := ispnClient.Schema(schemaName).Delete(); err != nil {
				return ctrl.Result{}, fmt.Errorf("delete schema '%s' from the server: %w", schemaName, err)
			}
			logger.Info("Removed schema from the server")
			return ctrl.Result{}, s.removeFinalizer()
		}
		return ctrl.Result{}, nil
	}

	// Don't push to the Infinispan server for resources created by the ConfigListener
	// When bidirectional sync is not available, always reconcile on server
	if !bidirectionalSync || s.reconcileOnServer() {
		validationErr, err := s.createOrUpdate()
		if err != nil {
			// Operational failure communicating with the server, requeue with backoff
			return ctrl.Result{}, err
		}
		if validationErr != "" {
			// The server rejected the schema content, surface to the user and stop as a retry won't help
			logger.V(1).Info("Schema rejected by the server", "error", validationErr)
			return ctrl.Result{}, s.update(func() error {
				instance.SetCondition(v2alpha1.ConditionReady, metav1.ConditionFalse, validationErr)
				return nil
			})
		}
		logger.Info("Created/Updated schema on the server")
	}

	// Always verify schema status on the server (the Operator is the sole owner of status)
	validationErr, err := s.checkSchemaStatus()
	if err != nil {
		// Operational failure retrieving the schema status, requeue with backoff
		return ctrl.Result{}, err
	}
	if validationErr != "" {
		logger.V(1).Info("Schema has server-side errors", "error", validationErr)
		return ctrl.Result{}, s.update(func() error {
			instance.SetCondition(v2alpha1.ConditionReady, metav1.ConditionFalse, validationErr)
			if !controllerutil.ContainsFinalizer(instance, constants.InfinispanFinalizer) {
				controllerutil.AddFinalizer(instance, constants.InfinispanFinalizer)
			}
			return nil
		})
	}

	err = s.update(func() error {
		instance.SetCondition(v2alpha1.ConditionReady, metav1.ConditionTrue, "")
		if bidirectionalSync {
			instance.SetCondition(v2alpha1.ConditionBidirectionalSync, metav1.ConditionTrue, "")
		}
		if !controllerutil.ContainsFinalizer(instance, constants.InfinispanFinalizer) {
			controllerutil.AddFinalizer(instance, constants.InfinispanFinalizer)
		}
		return nil
	})
	return ctrl.Result{}, err
}

func (r *schemaRequest) update(mutate func() error) error {
	return updateSchema(r.schema, r.ctx, r.Client, mutate)
}

// Determine if reconciliation was triggered by the ConfigListener
func (r *schemaRequest) reconcileOnServer() bool {
	if val, exists := r.schema.Annotations[constants.ListenerAnnotationGeneration]; exists {
		generation, _ := strconv.ParseInt(val, 10, 64)
		return generation < r.schema.GetGeneration()
	}
	return true
}

func (r *schemaRequest) markedForDeletion() bool {
	_, exists := r.schema.Annotations[constants.ListenerAnnotationDelete]
	return exists
}

func (r *schemaRequest) findReferencingCaches() ([]string, error) {
	cacheList := &v2alpha1.CacheList{}
	if err := r.List(r.ctx, cacheList, &client.ListOptions{Namespace: r.schema.Namespace}); err != nil {
		return nil, fmt.Errorf("list Cache CRs: %w", err)
	}
	var names []string
	for _, c := range cacheList.Items {
		if c.Spec.ClusterName == r.schema.Spec.ClusterName && c.HasSchemaRef(r.schema.Name) {
			names = append(names, c.Name)
		}
	}
	return names, nil
}

func (r *schemaRequest) removeFinalizer() error {
	if controllerutil.ContainsFinalizer(r.schema, constants.InfinispanFinalizer) {
		return r.update(func() error {
			removed := controllerutil.RemoveFinalizer(r.schema, constants.InfinispanFinalizer)
			if removed {
				r.logger.V(1).Info("Removed finalizer from the Schema CR")
			}
			return nil
		})
	}
	return nil
}

// createOrUpdate pushes the schema to the server.
// A non-empty validationErr means the server rejected the schema content (user-fixable,
// not retryable); err is reserved for operational failures communicating with the server (retryable).
func (r *schemaRequest) createOrUpdate() (validationErr string, err error) {
	schemaName := r.schema.GetSchemaName()
	schemaClient := r.ispnClient.Schema(schemaName)

	// Use PUT to create or update the schema
	response, err := schemaClient.CreateOrUpdate(r.schema.Spec.Schema)
	if err != nil {
		return "", fmt.Errorf("create or update schema '%s': %w", schemaName, err)
	}

	if response.Error != nil {
		return fmt.Sprintf("'%s', %s", response.Error.Message, response.Error.Cause), nil
	}

	return "", nil
}

// checkSchemaStatus queries the server for the schema's status.
// A non-empty validationErr means the schema exists on the server but is invalid (user-fixable,
// not retryable); err is reserved for operational failures querying the server (retryable).
func (r *schemaRequest) checkSchemaStatus() (validationErr string, err error) {
	schemaName := r.schema.GetSchemaName()
	schemas, err := r.ispnClient.Schemas().Names()
	if err != nil {
		return "", fmt.Errorf("verify schema '%s' status: %w", schemaName, err)
	}
	for _, s := range schemas {
		if s.Name == schemaName && s.Error != nil {
			return fmt.Sprintf("'%s', %s", s.Error.Message, s.Error.Cause), nil
		}
	}
	return "", nil
}

// SchemaListener methods for SSE event handling

var schemaNameRegexp = regexp.MustCompile("[^-a-z0-9]")

func (sl *SchemaListener) RemoveStaleResources(podName string) error {
	sl.Log.Info("Checking for stale schema resources")
	k8s := sl.Kubernetes
	ispn, err := NewInfinispanForPod(sl.Ctx, podName, sl.Infinispan, sl.VersionManager, k8s)
	if err != nil {
		return err
	}

	// Retrieve schemas defined on the server
	serverSchemas, err := ispn.Schemas().Names()
	if err != nil {
		return err
	}
	sl.Log.Debugf("Schemas defined on the server: '%v'", serverSchemas)

	// Create Set of server schema names for O(1) lookup
	serverSchemaSet := make(map[string]struct{}, len(serverSchemas))
	for _, s := range serverSchemas {
		serverSchemaSet[s.Name] = struct{}{}
	}

	// Retrieve list of all Schema CRs in namespace
	schemaList := &v2alpha1.SchemaList{}
	if err := k8s.Client.List(sl.Ctx, schemaList, &client.ListOptions{Namespace: sl.Infinispan.Namespace}); err != nil {
		return fmt.Errorf("unable to retrieve existing Schema resources: %w", err)
	}

	// Iterate over all existing CRs, marking for deletion any that do not have a schema definition on the server
	for _, s := range schemaList.Items {
		listenerCreated := kube.IsOwnedBy(&s, sl.Infinispan)
		_, schemaExists := serverSchemaSet[s.GetSchemaName()]
		sl.Log.Debugf("Checking if Schema CR '%s' is stale. ListenerCreated=%t. SchemaExists=%t", s.Name, listenerCreated, schemaExists)
		if listenerCreated && !schemaExists {
			if s.Annotations == nil {
				s.Annotations = make(map[string]string, 1)
			}
			s.Annotations[constants.ListenerAnnotationDelete] = "true"
			sl.Log.Infof("Marking stale Schema resource '%s' for deletion", s.Name)
			if err := k8s.Client.Update(sl.Ctx, &s); err != nil {
				if !errors.IsNotFound(err) {
					return fmt.Errorf("unable to mark Schema '%s' for deletion: %w", s.Name, err)
				}
			}
		}
	}
	return nil
}

func (sl *SchemaListener) CreateOrUpdate(data []byte) error {
	namespace := sl.Infinispan.Namespace
	clusterName := sl.Infinispan.Name
	schemaName, proto, schemaErrors, err := unmarshallSchemaEventConfig(data)
	if err != nil {
		return err
	}

	existingSchema, err := sl.findExistingSchemaCR(schemaName, clusterName)
	if err != nil {
		return err
	}

	k8sClient := sl.Kubernetes.Client

	if existingSchema == nil {
		sanitizedName := schemaNameRegexp.ReplaceAllString(strcase.ToKebab(schemaName), "-")
		errs := validation.IsDNS1123Subdomain(sanitizedName)
		if len(errs) > 0 {
			return fmt.Errorf("unable to create Schema Resource Name for schema=%s, cluster=%s: %s", schemaName, clusterName, fmt.Sprintf("%v", errs))
		}

		s := &v2alpha1.Schema{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: sanitizedName + "-",
				Namespace:    namespace,
				Annotations: map[string]string{
					constants.ListenerAnnotationGeneration: "1",
				},
			},
			Spec: v2alpha1.SchemaSpec{
				ClusterName: clusterName,
				Name:        schemaName,
				Schema:      proto,
			},
		}

		controllerutil.AddFinalizer(s, constants.InfinispanFinalizer)
		if err := controllerutil.SetOwnerReference(sl.Infinispan, s, k8sClient.Scheme()); err != nil {
			return err
		}

		sl.Log.Infof("Creating Schema CR for '%s'", schemaName)
		if err := k8sClient.Create(sl.Ctx, s); err != nil {
			return fmt.Errorf("unable to create Schema CR for schema '%s': %w", schemaName, err)
		}
		sl.Log.Infof("Schema CR '%s' created", s.Name)

		if schemaErrors != "" {
			sl.Log.Warnf("Schema '%s' has server-side errors: %s", schemaName, schemaErrors)
		}
	} else {
		// Update existing Schema CR
		maxRetries := 5
		for i := 1; i <= maxRetries; i++ {
			if existingSchema.Spec.Schema == proto {
				sl.Log.Debugf("Schema '%s' content on update has not changed, ignoring update", existingSchema.Name)
				break
			}

			_, err = controllerutil.CreateOrPatch(sl.Ctx, k8sClient, existingSchema, func() error {
				if existingSchema.CreationTimestamp.IsZero() {
					return errors.NewNotFound(schema.ParseGroupResource("schemas.infinispan.org"), existingSchema.Name)
				}
				if existingSchema.Annotations == nil {
					existingSchema.Annotations = make(map[string]string, 1)
				}
				controllerutil.AddFinalizer(existingSchema, constants.InfinispanFinalizer)
				existingSchema.Annotations[constants.ListenerAnnotationGeneration] = strconv.FormatInt(existingSchema.GetGeneration()+1, 10)
				existingSchema.Spec = v2alpha1.SchemaSpec{
					Name:        schemaName,
					ClusterName: clusterName,
					Schema:      proto,
				}
				return nil
			})
			if err == nil {
				break
			}

			if !errors.IsConflict(err) {
				return fmt.Errorf("unable to Update Schema CR '%s': %w", existingSchema.Name, err)
			}
			sl.Log.Errorf("Conflict encountered on Schema CR '%s' update. Retry %d..%d", existingSchema.Name, i, maxRetries)
		}
		if err != nil {
			return fmt.Errorf("unable to Update Schema CR %s after %d attempts", existingSchema.Name, maxRetries)
		}

		if schemaErrors != "" {
			sl.Log.Warnf("Schema '%s' has server-side errors: %s", schemaName, schemaErrors)
		}
	}
	return nil
}

func (sl *SchemaListener) Delete(data []byte) error {
	schemaName := string(data)
	sl.Log.Infof("Processing remove event for schema '%s'", schemaName)

	existingSchemaCr, err := sl.findExistingSchemaCR(schemaName, sl.Infinispan.Name)
	if existingSchemaCr == nil || err != nil {
		return err
	}

	if existingSchemaCr.Annotations != nil {
		_, controllerDelete := existingSchemaCr.Annotations[constants.ListenerControllerDelete]
		if controllerDelete {
			sl.Log.Infof("Retaining Schema CR '%s' as schema deletion was requested by the schema controller", existingSchemaCr.Name)
			return updateSchema(existingSchemaCr, sl.Ctx, sl.Kubernetes.Client, func() error {
				delete(existingSchemaCr.Annotations, constants.ListenerControllerDelete)
				return nil
			})
		}
	}

	s := &v2alpha1.Schema{}
	existingSchemaCr.DeepCopyInto(s)

	sl.Log.Infof("Marking Schema CR '%s' for removal", s.Name)
	_, err = controllerutil.CreateOrPatch(sl.Ctx, sl.Kubernetes.Client, s, func() error {
		if s.CreationTimestamp.IsZero() || !s.DeletionTimestamp.IsZero() {
			return errors.NewNotFound(schema.ParseGroupResource("schemas.infinispan.org"), s.Name)
		}
		if s.Annotations == nil {
			s.Annotations = make(map[string]string, 1)
		}
		s.Annotations[constants.ListenerAnnotationDelete] = "true"
		return nil
	})
	if errors.IsNotFound(err) {
		sl.Log.Debugf("Schema CR '%s' not found, nothing to do.", s.Name)
		return nil
	}
	return err
}

func (sl *SchemaListener) findExistingSchemaCR(schemaName, clusterName string) (*v2alpha1.Schema, error) {
	schemaList := &v2alpha1.SchemaList{}
	listOpts := &client.ListOptions{
		Namespace: sl.Infinispan.Namespace,
	}
	if err := sl.Kubernetes.Client.List(sl.Ctx, schemaList, listOpts); err != nil {
		return nil, fmt.Errorf("unable to list existing Schema CRs: %w", err)
	}

	var schemas []v2alpha1.Schema
	for _, s := range schemaList.Items {
		if s.GetSchemaName() == schemaName && s.Spec.ClusterName == clusterName {
			schemas = append(schemas, s)
		}
	}
	switch len(schemas) {
	case 0:
		sl.Log.Debugf("No existing Schema CR found for Schema=%s, Cluster=%s", schemaName, clusterName)
		return nil, nil
	case 1:
		sl.Log.Debugf("An existing Schema CR '%s' was found for Schema=%s, Cluster=%s", schemas[0].Name, schemaName, clusterName)
		return &schemas[0], nil
	default:
		y, _ := json.Marshal(schemas)
		return nil, fmt.Errorf("more than one Schema CR found for Schema=%s, Cluster=%s:\n%s", schemaName, clusterName, string(y))
	}
}

func updateSchema(s *v2alpha1.Schema, ctx context.Context, client client.Client, mutate func() error) error {
	_, err := controllerutil.CreateOrPatch(ctx, client, s, func() error {
		if s.CreationTimestamp.IsZero() {
			return errors.NewNotFound(schema.ParseGroupResource("schemas.infinispan.org"), s.Name)
		}
		return mutate()
	})
	if err != nil {
		return fmt.Errorf("update schema %s: %w", s.Name, err)
	}
	return nil
}

// unmarshallSchemaEventConfig extracts the schema name, proto content, and any errors from SSE event data
// Event format: {"schema":{"name":"person.proto","errors":"","proto":"message Person { ... }"}}
func unmarshallSchemaEventConfig(data []byte) (name, proto, schemaErrors string, err error) {
	type SchemaEvent struct {
		Schema struct {
			Name   string `json:"name"`
			Errors string `json:"errors"`
			Proto  string `json:"proto"`
		} `json:"schema"`
	}

	event := &SchemaEvent{}
	if err = json.Unmarshal(data, event); err != nil {
		return "", "", "", fmt.Errorf("unable to unmarshal schema event data: %w", err)
	}

	if event.Schema.Name == "" {
		return "", "", "", fmt.Errorf("unexpected schema event json format: %s", data)
	}

	return event.Schema.Name, event.Schema.Proto, event.Schema.Errors, nil
}
