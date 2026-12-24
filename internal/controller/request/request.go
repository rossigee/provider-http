/*
Copyright 2024 The Crossplane Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package request

import (
	"context"
	"fmt"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/controller"
	"github.com/crossplane/crossplane-runtime/v2/pkg/event"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/ratelimiter"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	xpv1 "github.com/crossplane/crossplane/apis/v2/core/v2"
	"github.com/pkg/errors"
	"github.com/rossigee/provider-http/apis/request/v1beta1"
	apisv1beta1 "github.com/rossigee/provider-http/apis/v1beta1"
	httpClient "github.com/rossigee/provider-http/internal/clients/http"
	"github.com/rossigee/provider-http/internal/controller/request/observe"
	"github.com/rossigee/provider-http/internal/controller/request/requestgen"
	"github.com/rossigee/provider-http/internal/controller/request/requestmapping"
	"github.com/rossigee/provider-http/internal/controller/request/statushandler"
	datapatcher "github.com/rossigee/provider-http/internal/data-patcher"
	"github.com/rossigee/provider-http/internal/features"
	"github.com/rossigee/provider-http/internal/tracing"
	"github.com/rossigee/provider-http/internal/utils"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	errNotRequest                   = "managed resource is not a Request custom resource"
	errTrackPCUsage                 = "cannot track ProviderConfig usage"
	errNewHttpClient                = "cannot create new Http client"
	errProviderNotRetrieved         = "provider could not be retrieved"
	errFailedToSendHttpRequest      = "something went wrong"
	errFailedToCheckIfUpToDate      = "failed to check if request is up to date"
	errFailedToUpdateStatusFailures = "failed to reset status failures counter"
	errFailedUpdateStatusConditions = "failed updating status conditions"
	errPatchDataToSecret            = "Warning, couldn't patch data from request to secret %s:%s:%s, error: %s"
	errGetLatestVersion             = "failed to get the latest version of the resource"
	errExtractCredentials           = "cannot extract credentials"
	errNoProviderConfig             = "no providerConfig specified"
)

// Setup adds a controller that reconciles Request managed resources.
func Setup(mgr ctrl.Manager, o controller.Options, timeout time.Duration) error {
	name := managed.ControllerName(v1beta1.RequestGroupKind)
	opts := []managed.ReconcilerOption{
		managed.WithExternalConnector(&connector{
			logger:          o.Logger,
			kube:            mgr.GetClient(),
			newHttpClientFn: httpClient.NewClient,
		}),
		managed.WithLogger(o.Logger.WithValues("controller", name)),
		managed.WithPollInterval(o.PollInterval),
		managed.WithTimeout(timeout),
		managed.WithRecorder(event.NewAPIRecorder(mgr.GetEventRecorder(name))),
	}
	if o.Features.Enabled(features.EnableAlphaManagementPolicies) {
		opts = append(opts, managed.WithManagementPolicies())
	}
	r := managed.NewReconciler(mgr,
		resource.ManagedKind(v1beta1.RequestGroupVersionKind),
		opts...)

	return ctrl.NewControllerManagedBy(mgr).
		Named(name).
		WithOptions(o.ForControllerRuntime()).
		WithEventFilter(resource.DesiredStateChanged()).
		For(&v1beta1.Request{}).
		Complete(ratelimiter.NewReconciler(name, r, o.GlobalRateLimiter))
}

// A connector is expected to produce an ExternalClient when its Connect method
// is called.
type connector struct {
	logger          logging.Logger
	kube            client.Client
	newHttpClientFn func(log logging.Logger, timeout time.Duration, creds string) (httpClient.Client, error)
}

// Connect creates a new external client using the provider config.
func (c *connector) Connect(ctx context.Context, mg resource.Managed) (managed.ExternalClient, error) {
	cr, ok := mg.(*v1beta1.Request)
	if !ok {
		return nil, errors.New(errNotRequest)
	}

	l := c.logger.WithValues("request", cr.Name)

	pc := &apisv1beta1.ProviderConfig{}
	pcRef := cr.GetProviderConfigReference()
	if pcRef == nil {
		return nil, errors.New(errNoProviderConfig)
	}
	n := types.NamespacedName{Name: pcRef.Name}
	if err := c.kube.Get(ctx, n, pc); err != nil {
		return nil, errors.Wrap(err, errProviderNotRetrieved)
	}

	var creds string
	if pc.Spec.Credentials.Source == xpv1.CredentialsSourceSecret {
		data, err := resource.CommonCredentialExtractor(ctx, pc.Spec.Credentials.Source, c.kube, pc.Spec.Credentials.CommonCredentialSelectors)
		if err != nil {
			return nil, errors.Wrap(err, errExtractCredentials)
		}

		creds = string(data)
	}

	h, err := c.newHttpClientFn(l, utils.WaitTimeout(cr.Spec.ForProvider.WaitTimeout), creds)
	if err != nil {
		return nil, errors.Wrap(err, errNewHttpClient)
	}

	return &external{
		localKube: c.kube,
		logger:    l,
		http:      h,
	}, nil
}

// An ExternalClient observes, then either creates, updates, or deletes an
// external resource to ensure it reflects the managed resource's desired state.
type external struct {
	localKube client.Client
	logger    logging.Logger
	http      httpClient.Client
}

func (c *external) Observe(ctx context.Context, mg resource.Managed) (managed.ExternalObservation, error) {
	cr, ok := mg.(*v1beta1.Request)
	if !ok {
		return managed.ExternalObservation{}, errors.New(errNotRequest)
	}
	_, span := tracing.StartSpanWithAttrs(ctx, "request.observe", "Request", cr.GetName(), "observe")
	defer span.End()

	observeRequestDetails, err := c.isUpToDate(ctx, cr)
	if err != nil && err.Error() == observe.ErrObjectNotFound {
		return managed.ExternalObservation{
			ResourceExists: false,
		}, nil
	}

	if err != nil {
		return managed.ExternalObservation{}, errors.Wrap(err, errFailedToCheckIfUpToDate)
	}

	// Get the latest version of the resource before updating
	if err := c.localKube.Get(ctx, types.NamespacedName{Name: cr.Name, Namespace: cr.Namespace}, cr); err != nil {
		return managed.ExternalObservation{}, errors.Wrap(err, errGetLatestVersion)
	}

	statusHandler, err := statushandler.NewStatusHandler(ctx, cr, observeRequestDetails.Details, observeRequestDetails.ResponseError, c.localKube, c.logger)
	if err != nil {
		return managed.ExternalObservation{}, err
	}

	synced := observeRequestDetails.Synced
	if synced {
		statusHandler.ResetFailures()
	}

	cr.Status.SetConditions(xpv1.Available())
	err = statusHandler.SetRequestStatus()
	if err != nil {
		return managed.ExternalObservation{}, errors.Wrap(err, " failed updating status")
	}

	// Generate connection details from request
	connectionDetails := c.generateConnectionDetails(cr)

	return managed.ExternalObservation{
		ResourceExists:    true,
		ResourceUpToDate:  synced,
		ConnectionDetails: connectionDetails,
	}, nil
}

// deployAction executes the action based on the given Request resource and Mapping configuration.
func (c *external) deployAction(ctx context.Context, cr *v1beta1.Request, action string) error {
	mapping, err := requestmapping.GetMapping(&cr.Spec.ForProvider, action, c.logger)
	if err != nil {
		c.logger.Info(err.Error())
		return nil
	}

	requestDetails, err := requestgen.GenerateValidRequestDetails(ctx, cr, mapping, c.localKube, c.logger)
	if err != nil {
		return err
	}

	details, err := c.sendHTTPRequest(ctx, mapping.Method, requestDetails.Url, requestDetails.Body, requestDetails.Headers, cr)
	datapatcher.ApplyResponseDataToSecrets(ctx, c.localKube, c.logger, &details.HttpResponse, cr.Spec.ForProvider.SecretInjectionConfigs, cr)

	statusHandler, err := statushandler.NewStatusHandler(ctx, cr, details, err, c.localKube, c.logger)
	if err != nil {
		return err
	}

	return statusHandler.SetRequestStatus()
}

func (c *external) Create(ctx context.Context, mg resource.Managed) (managed.ExternalCreation, error) {
	cr, ok := mg.(*v1beta1.Request)
	if !ok {
		return managed.ExternalCreation{}, errors.New(errNotRequest)
	}
	_, span := tracing.StartSpanWithAttrs(ctx, "request.create", "Request", cr.GetName(), "create")
	defer span.End()

	err := c.deployAction(ctx, cr, v1beta1.ActionCreate)
	if err != nil {
		return managed.ExternalCreation{}, errors.Wrap(err, errFailedToSendHttpRequest)
	}

	// Generate connection details from request
	connectionDetails := c.generateConnectionDetails(cr)

	return managed.ExternalCreation{
		ConnectionDetails: connectionDetails,
	}, nil
}

func (c *external) Update(ctx context.Context, mg resource.Managed) (managed.ExternalUpdate, error) {
	cr, ok := mg.(*v1beta1.Request)
	if !ok {
		return managed.ExternalUpdate{}, errors.New(errNotRequest)
	}
	_, span := tracing.StartSpanWithAttrs(ctx, "request.update", "Request", cr.GetName(), "update")
	defer span.End()

	return managed.ExternalUpdate{}, errors.Wrap(c.deployAction(ctx, cr, v1beta1.ActionUpdate), errFailedToSendHttpRequest)
}

func (c *external) Delete(ctx context.Context, mg resource.Managed) (managed.ExternalDelete, error) {
	cr, ok := mg.(*v1beta1.Request)
	if !ok {
		return managed.ExternalDelete{}, errors.New(errNotRequest)
	}
	_, span := tracing.StartSpanWithAttrs(ctx, "request.delete", "Request", cr.GetName(), "delete")
	defer span.End()

	return managed.ExternalDelete{}, errors.Wrap(c.deployAction(ctx, cr, v1beta1.ActionRemove), errFailedToSendHttpRequest)
}

func (c *external) Disconnect(ctx context.Context) error {
	// Nothing to disconnect for HTTP client
	return nil
}

// generateConnectionDetails creates connection details from HTTP request configuration
func (c *external) generateConnectionDetails(cr *v1beta1.Request) managed.ConnectionDetails {
	details := managed.ConnectionDetails{}

	// Add basic request information from RequestDetails
	if cr.Status.RequestDetails.Method != "" {
		details["method"] = []byte(cr.Status.RequestDetails.Method)
	}
	if cr.Status.RequestDetails.URL != "" {
		details["url"] = []byte(cr.Status.RequestDetails.URL)
	}
	if cr.Status.Response.StatusCode != 0 {
		details["statusCode"] = []byte(fmt.Sprintf("%d", cr.Status.Response.StatusCode))
	}

	return details
}

// sendHTTPRequest sends HTTP request using the appropriate method based on TLS configuration
func (c *external) sendHTTPRequest(ctx context.Context, method string, url string, body httpClient.Data, headers httpClient.Data, cr *v1beta1.Request) (httpClient.HttpDetails, error) {
	// Use new TLS-aware method if TLS configuration is provided
	if cr.Spec.ForProvider.TLSConfig != nil {
		return c.http.SendRequestWithTLS(ctx, method, url, body, headers, cr.Spec.ForProvider.TLSConfig)
	}

	// Fall back to old method for backward compatibility
	return c.http.SendRequest(ctx, method, url, body, headers, cr.Spec.ForProvider.InsecureSkipTLSVerify)
}
