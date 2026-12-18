package v1

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"

	"github.com/blang/semver/v4"
	consts "github.com/infinispan/infinispan-operator/controllers/constants"
	"github.com/infinispan/infinispan-operator/pkg/infinispan/version"
	kube "github.com/infinispan/infinispan-operator/pkg/kubernetes"
	admissionv1 "k8s.io/api/admission/v1"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

var (
	log              = ctrl.Log.WithName("webhook").WithName("Infinispan")
	eventRec         record.EventRecorder
	ServingCertsMode string
	versionManager   *version.Manager

	routeSupportMu sync.Mutex
	// routeSupported caches whether the OpenShift Route API is available. A nil value means
	// detection has not yet succeeded (e.g. discovery failed at startup) and must be retried
	// before the custom-host authorization check can make a decision.
	routeSupported *bool
)

func (i *Infinispan) SetupWebhookWithManager(mgr ctrl.Manager) (err error) {
	kubernetes := kube.NewKubernetesFromController(mgr)
	eventRec = mgr.GetEventRecorderFor("webhook-infinispan")
	ServingCertsMode = kubernetes.GetServingCertsMode(context.Background())
	// Warm Route API detection. A discovery failure here is only logged and is retried lazily in
	// authorizeCustomHost, so a transient startup error cannot silently disable the check.
	routeAPISupported(kubernetes)

	// Initialize supported Operand versions
	versionManager, err = version.ManagerFromEnv(OperatorOperandVersionEnvVarName)
	if err != nil {
		return
	}

	return ctrl.NewWebhookManagedBy(mgr).
		For(i).
		WithDefaulter(&InfinispanCustomDefaulter{}).
		WithValidator(&InfinispanCustomValidator{kubernetes: kubernetes}).
		Complete()
}

// routeAPISupported reports whether the OpenShift Route API is available (supported) and whether
// that could be determined at all (determined). The result is cached; a discovery error leaves the
// cache unset so the next call retries, ensuring a transient failure never permanently disables the
// custom-host authorization check.
func routeAPISupported(k *kube.Kubernetes) (supported, determined bool) {
	routeSupportMu.Lock()
	defer routeSupportMu.Unlock()
	if routeSupported == nil {
		s, err := k.IsGroupVersionSupported("route.openshift.io/v1", "Route")
		if err != nil {
			log.Error(err, "unable to determine whether the OpenShift Route API is available; custom-host authorization will be re-evaluated on demand")
			return false, false
		}
		routeSupported = &s
	}
	return *routeSupported, true
}

// +kubebuilder:webhook:path=/mutate-infinispan-org-v1-infinispan,mutating=true,failurePolicy=fail,sideEffects=None,groups=infinispan.org,resources=infinispans,verbs=create;update,versions=v1,name=minfinispan.kb.io,admissionReviewVersions={v1,v1beta1}

// InfinispanCustomDefaulter applies defaults to Infinispan resources. It implements
// the webhook.CustomDefaulter interface.
// +kubebuilder:object:generate=false
type InfinispanCustomDefaulter struct{}

var _ webhook.CustomDefaulter = &InfinispanCustomDefaulter{}

// Default implements webhook.CustomDefaulter so a webhook will be registered for the type
func (d *InfinispanCustomDefaulter) Default(_ context.Context, obj runtime.Object) error {
	i, ok := obj.(*Infinispan)
	if !ok {
		return fmt.Errorf("expected an Infinispan object but got %T", obj)
	}

	if i.Spec.Version == "" {
		i.Spec.Version = versionManager.Latest().Ref()
	}
	if i.Spec.Service.Type == "" {
		i.Spec.Service.Type = ServiceTypeDataGrid
	}
	if i.Spec.Container.Memory == "" {
		i.Spec.Container.Memory = consts.DefaultMemorySize.String()
	}

	i.InitServiceContainer()
	if i.IsDataGrid() {
		if i.Spec.Service.Container.Storage == nil {
			i.Spec.Service.Container.Storage = ptr.To(consts.DefaultPVSize.String())
		}
	}

	if i.Spec.Security.EndpointAuthentication == nil {
		i.Spec.Security.EndpointAuthentication = ptr.To(true)
	}
	if *i.Spec.Security.EndpointAuthentication {
		i.Spec.Security.EndpointSecretName = i.GetSecretName()
	} else if i.IsGeneratedSecret() {
		i.Spec.Security.EndpointSecretName = ""
	}
	if i.Spec.Upgrades == nil {
		i.Spec.Upgrades = &InfinispanUpgradesSpec{
			Type: UpgradeTypeShutdown,
		}
	}
	if i.Spec.ConfigListener == nil {
		i.Spec.ConfigListener = &ConfigListenerSpec{
			Enabled: true,
		}
	}
	if i.Spec.ConfigListener.Logging == nil {
		i.Spec.ConfigListener.Logging = &ConfigListenerLoggingSpec{
			Level: ConfigListenerLoggingInfo,
		}
	}

	if i.Spec.Scheduling == nil {
		i.Spec.Scheduling = &SchedulingSpec{}
	}

	if i.Spec.Scheduling.Affinity == nil {
		if i.Spec.Affinity != nil {
			i.Spec.Scheduling.Affinity = i.Spec.Affinity
			i.Spec.Affinity = nil
		} else {
			// The user hasn't configured Affinity, so we utilise the default strategy of preferring pods are deployed on distinct nodes
			i.Spec.Scheduling.Affinity = &corev1.Affinity{
				PodAntiAffinity: &corev1.PodAntiAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
						Weight: 100,
						PodAffinityTerm: corev1.PodAffinityTerm{
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"infinispan_cr": i.Name,
									"clusterName":   i.Name,
									"app":           "infinispan-pod",
								},
							},
							TopologyKey: "kubernetes.io/hostname",
						},
					}},
				},
			}
		}
	}

	i.ApplyEndpointEncryptionSettings(ServingCertsMode)

	if i.HasSites() {
		// Migrate Spec.Service.Locations Host and Port parameters into the unified URL schema
		for idx, location := range i.Spec.Service.Sites.Locations {
			if location.Host != nil && *location.Host != "" {
				port := consts.CrossSitePort
				if location.Port != nil && *location.Port > 0 {
					port = int(*location.Port)
				}
				// It's not possible to unset the Host and Port values so we must leave their values in place but never use them
				i.Spec.Service.Sites.Locations[idx].URL = fmt.Sprintf("%s://%s:%d", consts.StaticCrossSiteUriSchema, *location.Host, port)
			}
		}

		if i.Spec.Service.Sites.Local.Discovery == nil {
			i.Spec.Service.Sites.Local.Discovery = &DiscoverySiteSpec{}
		}
		if i.Spec.Service.Sites.Local.Discovery.Type == "" {
			i.Spec.Service.Sites.Local.Discovery.Type = GossipRouterType
		}
		if i.Spec.Service.Sites.Local.Discovery.LaunchGossipRouter == nil {
			i.Spec.Service.Sites.Local.Discovery.LaunchGossipRouter = ptr.To(true)
		}
		if i.Spec.Service.Sites.Local.Discovery.Heartbeats == nil {
			i.Spec.Service.Sites.Local.Discovery.Heartbeats = &GossipRouterHeartbeatSpec{}
		}
		if i.Spec.Service.Sites.Local.Discovery.Heartbeats.Enabled == nil {
			i.Spec.Service.Sites.Local.Discovery.Heartbeats.Enabled = ptr.To(true)
		}
		if i.Spec.Service.Sites.Local.Discovery.Heartbeats.Interval == nil {
			i.Spec.Service.Sites.Local.Discovery.Heartbeats.Interval = ptr.To(int64(10000))
		}
		if i.Spec.Service.Sites.Local.Discovery.Heartbeats.Timeout == nil {
			i.Spec.Service.Sites.Local.Discovery.Heartbeats.Timeout = ptr.To(int64(30000))
		}
	}

	if i.Spec.Jmx == nil {
		i.Spec.Jmx = &JmxSpec{}
	}
	return nil
}

// +kubebuilder:webhook:path=/validate-infinispan-org-v1-infinispan,mutating=false,failurePolicy=fail,sideEffects=None,groups=infinispan.org,resources=infinispans,verbs=create;update,versions=v1,name=vinfinispan.kb.io,admissionReviewVersions={v1,v1beta1}

// InfinispanCustomValidator validates Infinispan resources. It implements the
// webhook.CustomValidator interface.
// +kubebuilder:object:generate=false
type InfinispanCustomValidator struct {
	kubernetes *kube.Kubernetes
}

var _ webhook.CustomValidator = &InfinispanCustomValidator{}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type
func (v *InfinispanCustomValidator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	i, ok := obj.(*Infinispan)
	if !ok {
		return nil, fmt.Errorf("expected an Infinispan object but got %T", obj)
	}
	if w, err := i.validate(); err != nil {
		return w, err
	}
	return nil, v.authorizeCustomHost(ctx, i, nil)
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type
func (v *InfinispanCustomValidator) ValidateUpdate(ctx context.Context, oldRuntimeObj, newRuntimeObj runtime.Object) (admission.Warnings, error) {
	i, ok := newRuntimeObj.(*Infinispan)
	if !ok {
		return nil, fmt.Errorf("expected an Infinispan object but got %T", newRuntimeObj)
	}
	old, ok := oldRuntimeObj.(*Infinispan)
	if !ok {
		return nil, fmt.Errorf("expected an Infinispan object but got %T", oldRuntimeObj)
	}

	if w, err := i.validate(); err != nil {
		return w, err
	}

	var allErrs field.ErrorList
	if old.Spec.Version != "" {
		// We know the versions must be valid as they have already been validated, so the error will always be nil
		operand, _ := versionManager.WithRef(i.Spec.Version)
		oldOperand, err := versionManager.WithRef(old.Spec.Version)

		var unknown *version.UnknownError
		// If the oldOperand has been removed, then no validation required as we must upgrade to a newer version
		if !errors.As(err, &unknown) {
			if i.GracefulShutdownUpgrades() {
				// Version downgrades are not supported with Graceful Shutdown
				if operand.LT(oldOperand) {
					detail := fmt.Sprintf("Version downgrading not supported. Existing='%s', Requested='%s'.", oldOperand.Ref(), operand.Ref())
					allErrs = append(allErrs, field.Forbidden(field.NewPath("spec").Child("version"), detail))
				}
			} else if i.InPlaceRollingUpgrades() {
				// Version downgrades are not supported with Rolling upgrades
				if operand.LT(oldOperand) {
					detail := fmt.Sprintf("Version downgrading not supported. Existing='%s', Requested='%s'.", oldOperand.Ref(), operand.Ref())
					allErrs = append(allErrs, field.Forbidden(field.NewPath("spec").Child("version"), detail))
				} else if !minorStreamMatch(oldOperand, operand) {
					detail := fmt.Sprintf("Major and minor version of the Operands has to match when using 'InPlaceRolling' upgrade type. To upgrade to a new major or minor set spec.upgrades.type to 'Shutdown'. Existing='%s', Requested='%s'.", oldOperand.Ref(), operand.Ref())
					allErrs = append(allErrs, field.Forbidden(field.NewPath("spec").Child("version"), detail))
				}
			} else if operand.LT(oldOperand) {
				if old.Status.HotRodRollingUpgradeStatus == nil {
					detail := fmt.Sprintf("Version rollback only supported when a HotRodRolling Upgrade is in progress. Existing='%s', Requested='%s'.", oldOperand.Ref(), operand.Ref())
					allErrs = append(allErrs, field.Forbidden(field.NewPath("spec").Child("version"), detail))
				} else {
					// Only allow upgrades to be rolled back to the original source version
					validRollbackOperand, _ := versionManager.WithRef(i.Status.HotRodRollingUpgradeStatus.SourceVersion)
					if !validRollbackOperand.EQ(operand) {
						detail := fmt.Sprintf("Hot Rod Rolling Upgrades can only be rolled back to the original source version. Existing='%s', Source='%s', Requested='%s'.",
							oldOperand.Ref(), validRollbackOperand.Ref(), operand.Ref())
						allErrs = append(allErrs, field.Forbidden(field.NewPath("spec").Child("version"), detail))
					}
				}
			}
		}
	}

	if old.Spec.Jmx != nil && old.Spec.Jmx.Enabled != i.Spec.Jmx.Enabled {
		allErrs = append(allErrs, field.Forbidden(field.NewPath("spec").Child("jmx"), "JMX configuration is immutable and cannot be updated after initial Infinispan creation"))
	}

	if old.IsDataGrid() && i.IsCache() {
		msg := "CacheService is no longer supported."
		err := field.Forbidden(field.NewPath("spec").Child("service").Child("type"), msg)
		allErrs = append(allErrs, err)
	}

	if i.Spec.Service.Container != nil && old.Spec.Service.Container != nil {
		if !ptr.Equal(old.Spec.Service.Container.Storage, i.Spec.Service.Container.Storage) {
			allErrs = append(allErrs, field.Forbidden(field.NewPath("spec").Child("service").Child("container").Child("storage"), "Storage configuration is immutable and cannot be updated after initial Infinispan creation"))
		}

		if old.Spec.Service.Container.StorageClassName != i.Spec.Service.Container.StorageClassName {
			allErrs = append(allErrs, field.Forbidden(field.NewPath("spec").Child("service").Child("container").Child("storageClassName"), "StorageClassName is immutable and cannot be updated after initial Infinispan creation"))
		}

		if old.Spec.Service.Container.EphemeralStorage != i.Spec.Service.Container.EphemeralStorage {
			allErrs = append(allErrs, field.Forbidden(field.NewPath("spec").Child("service").Child("container").Child("ephemeralStorage"), "EphemeralStorage is immutable and cannot be updated after initial Infinispan creation"))
		}
	}

	if w, err := errorListToError(i, allErrs); err != nil {
		return w, err
	}
	return nil, v.authorizeCustomHost(ctx, i, old)
}

func minorStreamMatch(operand1, operand2 version.Operand) bool {
	if operand1.DownstreamVersion != nil {
		majorMatch := operand1.DownstreamVersion.Major == operand2.DownstreamVersion.Major
		minorMatch := operand1.DownstreamVersion.Minor == operand2.DownstreamVersion.Minor
		return majorMatch && minorMatch
	}

	majorMatch := operand1.UpstreamVersion.Major == operand2.UpstreamVersion.Major
	minorMatch := operand1.UpstreamVersion.Minor == operand2.UpstreamVersion.Minor
	return majorMatch && minorMatch
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type
func (v *InfinispanCustomValidator) ValidateDelete(_ context.Context, _ runtime.Object) (admission.Warnings, error) {
	// TODO(user): change verbs to "verbs=create;update;delete" if you want to enable deletion validation.
	return nil, nil
}

// authorizeCustomHost enforces, on OpenShift, that the user requesting a custom Route hostname is
// themselves authorized for the routes/custom-host subresource. The operator's ServiceAccount holds
// that platform-gated permission, so without this check a user who can only create/update Infinispan
// CRs could have the operator claim arbitrary Route hostnames on their behalf (CVE-2026-133354).
//
// old is nil on create. Only the act of introducing or retargeting a non-empty host is gated;
// clearing a host (or leaving it unchanged) is always allowed, since it claims no hostname.
func (v *InfinispanCustomValidator) authorizeCustomHost(ctx context.Context, i, old *Infinispan) error {
	if !customHostClaimed(i, old) {
		return nil
	}

	supported, determined := routeAPISupported(v.kubernetes)
	if !determined {
		// Route API availability is unknown (discovery failed) and a custom host is being claimed;
		// fail closed rather than silently skip the authorization check.
		return fmt.Errorf("unable to determine OpenShift Route API availability to authorize custom Route host; please retry")
	}
	if !supported {
		// Not OpenShift: the Route expose type maps to an Ingress whose host is not a privileged
		// operation, so no routes/custom-host authorization is required.
		return nil
	}

	req, err := admission.RequestFromContext(ctx)
	if err != nil {
		// Without the AdmissionRequest we cannot identify the requester; fail closed.
		return fmt.Errorf("unable to authorize custom Route host: %w", err)
	}

	verb := "create"
	if req.Operation == admissionv1.Update {
		verb = "update"
	}

	extra := make(map[string]authzv1.ExtraValue, len(req.UserInfo.Extra))
	for k, val := range req.UserInfo.Extra {
		extra[k] = authzv1.ExtraValue(val)
	}

	sar := &authzv1.SubjectAccessReview{
		Spec: authzv1.SubjectAccessReviewSpec{
			User:   req.UserInfo.Username,
			UID:    req.UserInfo.UID,
			Groups: req.UserInfo.Groups,
			Extra:  extra,
			ResourceAttributes: &authzv1.ResourceAttributes{
				Namespace:   i.Namespace,
				Verb:        verb,
				Group:       "route.openshift.io",
				Resource:    "routes",
				Subresource: "custom-host",
			},
		},
	}

	if err := v.kubernetes.Client.Create(ctx, sar); err != nil {
		return fmt.Errorf("unable to verify authorization for custom Route host: %w", err)
	}

	if !sar.Status.Allowed {
		return apierrors.NewForbidden(
			schema.GroupResource{Group: GroupVersion.Group, Resource: "infinispans"},
			i.Name,
			fmt.Errorf("setting or changing a custom Route host requires '%s' permission on routes/custom-host (route.openshift.io) in namespace %q", verb, i.Namespace),
		)
	}
	return nil
}

// customHostClaimed reports whether the desired spec introduces or retargets a non-empty custom
// Route host (endpoint or cross-site) relative to old (nil on create). Clearing or leaving a host
// unchanged returns false.
func customHostClaimed(i, old *Infinispan) bool {
	// Endpoint Route host. A host is newly claimed unless the old spec was already a Route exposing
	// the same host; switching to Route from another expose type (e.g. LoadBalancer) while keeping
	// the same Host value is a new claim and must be gated.
	if i.Spec.Expose != nil && i.Spec.Expose.Type == ExposeTypeRoute && i.Spec.Expose.Host != "" {
		if old == nil || old.Spec.Expose == nil ||
			old.Spec.Expose.Type != ExposeTypeRoute ||
			old.Spec.Expose.Host != i.Spec.Expose.Host {
			return true
		}
	}
	// Cross-site Route host, with the same old-type comparison.
	if i.HasSites() &&
		i.Spec.Service.Sites.Local.Expose.Type == CrossSiteExposeTypeRoute &&
		i.Spec.Service.Sites.Local.Expose.RouteHostName != "" {
		newHost := i.Spec.Service.Sites.Local.Expose.RouteHostName
		if old == nil || !old.HasSites() ||
			old.Spec.Service.Sites.Local.Expose.Type != CrossSiteExposeTypeRoute ||
			old.Spec.Service.Sites.Local.Expose.RouteHostName != newHost {
			return true
		}
	}
	return false
}

func (i *Infinispan) validate() (admission.Warnings, error) {
	var allErrs field.ErrorList

	operand, err := versionManager.WithRef(i.Spec.Version)
	if err != nil {
		allErrs = append(allErrs, field.Invalid(field.NewPath("spec").Child("version"), i.Spec.Version, err.Error()))
	} else if operand.Deprecated {
		msg := fmt.Sprintf("Infinispan version '%s' will be removed in a subsequent Operator release. You must upgrade to a non-deprecated release before upgrading the Operator.", i.Spec.Version)
		eventRec.Event(i, corev1.EventTypeWarning, "DeprecatedOperandVersion", msg)
	}

	validateRequestLimits(
		i.Spec.Container.CPU,
		i.Spec.Container.GetCpuResources,
		field.NewPath("spec").Child("container").Child("cpu"),
		&allErrs,
	)

	_, memLimit := validateRequestLimits(
		i.Spec.Container.Memory,
		i.Spec.Container.GetMemoryResources,
		field.NewPath("spec").Child("container").Child("memory"),
		&allErrs,
	)

	// Warn if memory size exceeds persistent vol
	if i.IsDataGrid() && !i.IsEphemeralStorage() && i.StorageSize() != "" {
		size, err := resource.ParseQuantity(i.StorageSize())
		if err != nil {
			allErrs = append(allErrs, field.Invalid(field.NewPath("spec").Child("service").Child("container").Child("storage"), i.Spec.Service.Container.Storage, err.Error()))
		} else if size.Cmp(memLimit) < 0 {
			errMsg := "Persistent volume size is less than memory size. Graceful shutdown may not work."
			eventRec.Event(i, corev1.EventTypeWarning, "LowPersistenceStorage", errMsg)
			log.Info(errMsg, "Request.Namespace", i.Namespace, "Request.Name", i.Name)
		}
	}

	if i.IsCache() {
		msg := "CacheService is no longer supported."
		err := field.Forbidden(field.NewPath("spec").Child("service").Child("type"), msg)
		allErrs = append(allErrs, err)
	}

	if i.Spec.Autoscale != nil {
		msg := "Autoscale is no longer supported. Please remove spec.autoscale field."
		err := field.Forbidden(field.NewPath("spec").Child("autoscale"), msg)
		allErrs = append(allErrs, err)
	}

	if i.IsEncryptionEnabled() {
		e := i.Spec.Security.EndpointEncryption
		if e.CertSecretName == "" {
			msg := fmt.Sprintf("field must be provided for 'spec.security.endpointEncryption.certificateSourceType=%s' to be configured", CertificateSourceTypeSecret)
			err := field.Required(field.NewPath("spec").Child("security").Child("endpointEncryption").Child("certSecretName"), msg)
			allErrs = append(allErrs, err)
		}

		if e.CertServiceName != "" && e.Type == CertificateSourceTypeSecret {
			msg := fmt.Sprintf(".certServiceName cannot be configured with Encryption .type=%s", CertificateSourceTypeSecret)
			err := field.Forbidden(field.NewPath("spec").Child("security").Child("endpointEncryption").Child("certServiceName"), msg)
			allErrs = append(allErrs, err)
		}
	}

	if cl := i.Spec.ConfigListener; cl != nil {
		path := field.NewPath("spec").Child("configListener")
		if cl.CPU != "" {
			req, limit, err := cl.CpuResources()
			if err != nil {
				allErrs = append(allErrs, field.Invalid(path.Child("cpu"), cl.CPU, err.Error()))
			}

			if req.Cmp(limit) > 0 {
				msg := fmt.Sprintf("CPU request '%s' exceeds limit '%s'", req.String(), limit.String())
				allErrs = append(allErrs, field.Invalid(path.Child("cpu"), cl.CPU, msg))
			}
		}

		if cl.Memory != "" {
			req, limit, err := cl.MemoryResources()
			if err != nil {
				allErrs = append(allErrs, field.Invalid(path.Child("memory"), cl.Memory, err.Error()))
			}

			if req.Cmp(limit) > 0 {
				msg := fmt.Sprintf("Memory request '%s' exceeds limit '%s'", req.String(), limit.String())
				allErrs = append(allErrs, field.Invalid(path.Child("memory"), cl.Memory, msg))
			}
		}
	}

	// Validate Rolling Upgrades compatibility
	if i.Spec.Upgrades.Type == UpgradeTypeInPlaceRolling {
		operand, _ = versionManager.WithRef(i.Spec.Version)
		if operand.UpstreamVersion.Major < 16 {
			msg := fmt.Sprintf("'%s' upgrade type is not supported with version '%s'", UpgradeTypeInPlaceRolling, operand.Ref())
			err := field.Forbidden(field.NewPath("spec").Child("upgrades").Child("type"), msg)
			allErrs = append(allErrs, err)
		}
	}

	// Validate Hot Rod Rolling Upgrades
	if i.Spec.Upgrades.Type == UpgradeTypeHotRodRolling {
		if !i.IsDataGrid() {
			msg := fmt.Sprintf("%s upgrades only supported with 'spec.service.type=%s'", UpgradeTypeHotRodRolling, ServiceTypeDataGrid)
			err := field.Forbidden(field.NewPath("spec").Child("service").Child("type"), msg)
			allErrs = append(allErrs, err)
		}

		if i.Spec.Service.Sites != nil {
			msg := fmt.Sprintf("XSite not supported with %s upgrades", UpgradeTypeHotRodRolling)
			err := field.Forbidden(field.NewPath("spec").Child("service").Child("sites"), msg)
			allErrs = append(allErrs, err)
		}
	}

	if i.HasExternalArtifacts() {
		path := field.NewPath("spec").Child("dependencies")
		for i, artifact := range i.Spec.Dependencies.Artifacts {
			f := path.Child("artifacts").Index(i)
			if artifact.Url == "" && artifact.Maven == "" {
				allErrs = append(allErrs, field.Required(f, "'artifact.Url' OR 'artifact.Maven' must be supplied"))
			} else if artifact.Url != "" && artifact.Maven != "" {
				allErrs = append(allErrs, field.Duplicate(f, "At most one of ['artifact.Url', 'artifact.Maven'] must be configured"))
			}
		}

		validateRequestLimits(
			i.Spec.Dependencies.InitContainer.CPU,
			i.Spec.Dependencies.InitContainer.CpuResources,
			path.Child("initContainer").Child("cpu"),
			&allErrs,
		)

		validateRequestLimits(
			i.Spec.Dependencies.InitContainer.Memory,
			i.Spec.Dependencies.InitContainer.MemoryResources,
			path.Child("initContainer").Child("memory"),
			&allErrs,
		)
	}

	if i.IsEphemeralStorage() {
		errMsg := "Ephemeral storage configured. All data will be lost on cluster shutdown and restart."
		eventRec.Event(i, corev1.EventTypeWarning, "EphemeralStorageEnables", "Ephemeral storage configured. All data will be lost on cluster shutdown and restart.")
		log.Info(errMsg, "Request.Namespace", i.Namespace, "Request.Name", i.Name)
	}

	// validate Gossip Router resources requests
	if i.HasSites() {
		gr := i.Spec.Service.Sites.Local.Discovery
		if gr != nil {
			path := field.NewPath("spec").Child("service").Child("sites").Child("local").Child("discovery")
			if gr.CPU != "" {
				req, limit, err := gr.CpuResources()
				if err != nil {
					allErrs = append(allErrs, field.Invalid(path.Child("cpu"), gr.CPU, err.Error()))
				}

				if req.Cmp(limit) > 0 {
					msg := fmt.Sprintf("CPU request '%s' exceeds limit '%s'", req.String(), limit.String())
					allErrs = append(allErrs, field.Invalid(path.Child("cpu"), gr.CPU, msg))
				}
			}

			if gr.Memory != "" {
				req, limit, err := gr.MemoryResources()
				if err != nil {
					allErrs = append(allErrs, field.Invalid(path.Child("memory"), gr.Memory, err.Error()))
				}

				if req.Cmp(limit) > 0 {
					msg := fmt.Sprintf("Memory request '%s' exceeds limit '%s'", req.String(), limit.String())
					allErrs = append(allErrs, field.Invalid(path.Child("memory"), gr.Memory, msg))
				}
			}

			// validate heartbeats interval and timeout
			if gr.Heartbeats != nil && gr.Heartbeats.Enabled != nil && *gr.Heartbeats.Enabled {
				var interval, timeout int64
				if gr.Heartbeats.Interval == nil {
					interval = 10000
				} else {
					interval = *gr.Heartbeats.Interval
				}
				if gr.Heartbeats.Timeout == nil {
					timeout = 30000
				} else {
					timeout = *gr.Heartbeats.Timeout
				}
				if interval <= 0 {
					msg := fmt.Sprintf("Heartbeats interval must be a positive integer ('%s')", strconv.FormatInt(interval, 10))
					allErrs = append(allErrs, field.Invalid(path.Child("hearbeats").Child("interval"), interval, msg))
				}
				if timeout <= 0 {
					msg := fmt.Sprintf("Heartbeats timeout must be a positive integer ('%s')", strconv.FormatInt(timeout, 10))
					allErrs = append(allErrs, field.Invalid(path.Child("hearbeats").Child("timeout"), timeout, msg))
				}
				if interval >= timeout {
					msg := fmt.Sprintf("Heartbeats interval ('%s') must be less than timeout ('%s')", strconv.FormatInt(interval, 10), strconv.FormatInt(timeout, 10))
					allErrs = append(allErrs, field.Invalid(path.Child("hearbeats").Child("interval"), interval, msg))
					allErrs = append(allErrs, field.Invalid(path.Child("hearbeats").Child("timeout"), timeout, msg))
				}
			}
		}

		// print a warning if the truststore is not configured
		if i.IsSiteTLSEnabled() && i.Spec.Service.Sites.Local.Encryption.TrustStore == nil {
			errMsg := "The Trust Store for Cross-Site Encryption is recommended but it is not configured. It will fallback to the JVM default Trust Store."
			eventRec.Event(i, corev1.EventTypeWarning, "CrossSiteTrustStoreMissing", errMsg)
			log.Info(errMsg, "Request.Namespace", i.Namespace, "Request.Name", i.Name)
		}

		if !i.IsSiteTLSEnabled() && i.Spec.Service.Sites.Local.Expose.Type == CrossSiteExposeTypeRoute {
			allErrs = append(allErrs, field.Required(field.NewPath("spec").Child("service").Child("sites").Child("local").Child("encryption").Child("transportKeyStore"), "Expose type Route requires encryption."))
		}
	}

	if i.Spec.CloudEvents != nil && operand.UpstreamVersion.GTE(semver.Version{Major: 15}) {
		errMsg := "CloudEvents have been removed since Infinispan 15.0.0, ignoring configuration."
		eventRec.Event(i, corev1.EventTypeWarning, "CloudEventsRemoved", errMsg)
		log.Info(errMsg, "Request.Namespace", i.Namespace, "Request.Name", i.Name)
	}

	validateProbes := func(c *ContainerProbeSpec, path *field.Path, readinessProbe bool) {
		checkMinVal := func(val, min int32, path *field.Path) {
			if val < min {
				msg := fmt.Sprintf("Probe value must be greater than or equal to '%d'", min)
				allErrs = append(allErrs, field.Invalid(path, val, msg))
			}
		}
		checkMinVal(*c.InitialDelaySeconds, 0, path.Child("initialDelaySeconds"))
		checkMinVal(*c.FailureThreshold, 1, path.Child("failureThreshold"))
		checkMinVal(*c.PeriodSeconds, 1, path.Child("periodSeconds"))
		checkMinVal(*c.TimeoutSeconds, 1, path.Child("timeoutSeconds"))

		path = path.Child("successThreshold")
		if val := *c.SuccessThreshold; readinessProbe {
			checkMinVal(val, 1, path)
		} else if val != 1 {
			allErrs = append(allErrs, field.Invalid(path, val, "Value must be equal to 1"))
		}
	}
	path := field.NewPath("spec").Child("service").Child("container")
	validateProbes(&i.Spec.Service.Container.LivenessProbe, path.Child("livenessProbe"), false)
	validateProbes(&i.Spec.Service.Container.ReadinessProbe, path.Child("readinessProbe"), true)
	validateProbes(&i.Spec.Service.Container.StartupProbe, path.Child("startupProbe"), false)

	return errorListToError(i, allErrs)
}

func validateRequestLimits(val string, fn func() (req, limit resource.Quantity, err error), path *field.Path, allErrs *field.ErrorList) (req resource.Quantity, limit resource.Quantity) {
	if val == "" {
		return
	}

	req, limit, err := fn()
	if err != nil {
		*allErrs = append(*allErrs, field.Invalid(path, val, err.Error()))
	}

	if req.Cmp(limit) > 0 {
		msg := fmt.Sprintf("Request '%s' exceeds limit '%s'", req.String(), limit.String())
		*allErrs = append(*allErrs, field.Invalid(path, val, msg))
	}
	return
}

func errorListToError(i *Infinispan, allErrs field.ErrorList) (admission.Warnings, error) {
	if len(allErrs) != 0 {
		return nil, apierrors.NewInvalid(
			schema.GroupKind{Group: GroupVersion.Group, Kind: "Infinispan"},
			i.Name, allErrs)
	}
	return nil, nil
}
