package v1

import (
	"context"
	"errors"
	"testing"

	kube "github.com/infinispan/infinispan-operator/pkg/kubernetes"
	admissionv1 "k8s.io/api/admission/v1"
	authnv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func exposeInfinispan(exposeType ExposeType, host string) *Infinispan {
	return &Infinispan{
		Spec: InfinispanSpec{
			Expose: &ExposeSpec{Type: exposeType, Host: host},
		},
	}
}

func routeInfinispan(host string) *Infinispan {
	return exposeInfinispan(ExposeTypeRoute, host)
}

func xsiteInfinispan(exposeType CrossSiteExposeType, routeHostName string) *Infinispan {
	i := &Infinispan{
		Spec: InfinispanSpec{
			Service: InfinispanServiceSpec{
				Type:  ServiceTypeDataGrid,
				Sites: &InfinispanSitesSpec{},
			},
		},
	}
	i.Spec.Service.Sites.Local.Expose.Type = exposeType
	i.Spec.Service.Sites.Local.Expose.RouteHostName = routeHostName
	return i
}

func xsiteRoute(routeHostName string) *Infinispan {
	return xsiteInfinispan(CrossSiteExposeTypeRoute, routeHostName)
}

func TestCustomHostClaimed(t *testing.T) {
	tests := []struct {
		name string
		new  *Infinispan
		old  *Infinispan
		want bool
	}{
		{"create without host", routeInfinispan(""), nil, false},
		{"create with host", routeInfinispan("foo.example.com"), nil, true},
		{"create host but type not Route", exposeInfinispan(ExposeTypeLoadBalancer, "foo.example.com"), nil, false},
		{"create no expose", &Infinispan{}, nil, false},
		{"update unchanged host", routeInfinispan("foo.example.com"), routeInfinispan("foo.example.com"), false},
		{"update retarget host", routeInfinispan("bar.example.com"), routeInfinispan("foo.example.com"), true},
		{"update introduce host", routeInfinispan("foo.example.com"), routeInfinispan(""), true},
		{"update clear host", routeInfinispan(""), routeInfinispan("foo.example.com"), false},
		{"update remove expose entirely", &Infinispan{}, routeInfinispan("foo.example.com"), false},
		// Switching expose type to Route while keeping the same Host is a new claim.
		{"update LoadBalancer to Route same host", routeInfinispan("foo.example.com"), exposeInfinispan(ExposeTypeLoadBalancer, "foo.example.com"), true},
		{"update NodePort to Route same host", routeInfinispan("foo.example.com"), exposeInfinispan(ExposeTypeNodePort, "foo.example.com"), true},
		{"xsite create with host", xsiteRoute("site.example.com"), nil, true},
		{"xsite create without host", xsiteRoute(""), nil, false},
		{"xsite retarget host", xsiteRoute("new.example.com"), xsiteRoute("old.example.com"), true},
		{"xsite clear host", xsiteRoute(""), xsiteRoute("old.example.com"), false},
		{"xsite unchanged host", xsiteRoute("site.example.com"), xsiteRoute("site.example.com"), false},
		{"xsite LoadBalancer to Route same host", xsiteRoute("site.example.com"), xsiteInfinispan(CrossSiteExposeTypeLoadBalancer, "site.example.com"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := customHostClaimed(tt.new, tt.old); got != tt.want {
				t.Errorf("customHostClaimed() = %v, want %v", got, tt.want)
			}
		})
	}
}

// stubSARClient satisfies client.Client via embedding and only implements Create, which it uses to
// simulate a SubjectAccessReview response (or a client error). All other methods are unused.
type stubSARClient struct {
	client.Client
	allowed   bool
	createErr error
}

func (s stubSARClient) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	if s.createErr != nil {
		return s.createErr
	}
	if sar, ok := obj.(*authzv1.SubjectAccessReview); ok {
		sar.Status.Allowed = s.allowed
	}
	return nil
}

func withRequest(op admissionv1.Operation) context.Context {
	return admission.NewContextWithRequest(context.Background(), admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: op,
			UserInfo:  authnv1.UserInfo{Username: "alice", Groups: []string{"system:authenticated"}},
		},
	})
}

func boolPtr(b bool) *bool { return &b }

func TestAuthorizeCustomHost(t *testing.T) {
	// Restore the package-level detection cache after mutating it.
	orig := routeSupported
	t.Cleanup(func() { routeSupported = orig })

	tests := []struct {
		name          string
		routeSupport  *bool // value forced into the detection cache; nil forces re-detection
		restConfig    *rest.Config
		ctx           context.Context
		validator     func() *InfinispanCustomValidator
		cr            *Infinispan
		old           *Infinispan
		wantErr       bool
		wantForbidden bool
	}{
		{
			name:         "no host claimed is always allowed",
			routeSupport: boolPtr(true),
			ctx:          withRequest(admissionv1.Create),
			validator:    func() *InfinispanCustomValidator { return newValidator(stubSARClient{allowed: false}) },
			cr:           routeInfinispan(""),
		},
		{
			name:         "not openshift skips the check",
			routeSupport: boolPtr(false),
			ctx:          withRequest(admissionv1.Create),
			validator:    func() *InfinispanCustomValidator { return newValidator(stubSARClient{allowed: false}) },
			cr:           routeInfinispan("foo.example.com"),
		},
		{
			name:         "authorized request is allowed",
			routeSupport: boolPtr(true),
			ctx:          withRequest(admissionv1.Create),
			validator:    func() *InfinispanCustomValidator { return newValidator(stubSARClient{allowed: true}) },
			cr:           routeInfinispan("foo.example.com"),
		},
		{
			name:          "unauthorized request is forbidden",
			routeSupport:  boolPtr(true),
			ctx:           withRequest(admissionv1.Create),
			validator:     func() *InfinispanCustomValidator { return newValidator(stubSARClient{allowed: false}) },
			cr:            routeInfinispan("foo.example.com"),
			wantErr:       true,
			wantForbidden: true,
		},
		{
			name:         "SAR client error fails closed",
			routeSupport: boolPtr(true),
			ctx:          withRequest(admissionv1.Update),
			validator:    func() *InfinispanCustomValidator { return newValidator(stubSARClient{createErr: errors.New("boom")}) },
			cr:           routeInfinispan("foo.example.com"),
			old:          routeInfinispan("bar.example.com"),
			wantErr:      true,
		},
		{
			name:         "missing admission request fails closed",
			routeSupport: boolPtr(true),
			ctx:          context.Background(),
			validator:    func() *InfinispanCustomValidator { return newValidator(stubSARClient{allowed: true}) },
			cr:           routeInfinispan("foo.example.com"),
			wantErr:      true,
		},
		{
			name:         "undetermined route support fails closed",
			routeSupport: nil,
			restConfig:   &rest.Config{Host: "https://127.0.0.1:1"},
			ctx:          withRequest(admissionv1.Create),
			validator:    func() *InfinispanCustomValidator { return newValidator(stubSARClient{allowed: true}) },
			cr:           routeInfinispan("foo.example.com"),
			wantErr:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			routeSupported = tt.routeSupport
			v := tt.validator()
			if tt.restConfig != nil {
				v.kubernetes.RestConfig = tt.restConfig
			}
			err := v.authorizeCustomHost(tt.ctx, tt.cr, tt.old)
			if tt.wantErr != (err != nil) {
				t.Fatalf("authorizeCustomHost() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantForbidden && !apierrors.IsForbidden(err) {
				t.Fatalf("expected Forbidden error, got %v", err)
			}
		})
	}
}

func newValidator(c client.Client) *InfinispanCustomValidator {
	return &InfinispanCustomValidator{kubernetes: &kube.Kubernetes{Client: c}}
}
