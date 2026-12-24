/*
Copyright 2023 The Crossplane Authors.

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

package disposablerequest

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/controller"
	"github.com/crossplane/crossplane-runtime/v2/pkg/event"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/ratelimiter"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	xpv1 "github.com/crossplane/crossplane/apis/v2/core/v2"
	"github.com/pkg/errors"
	"github.com/rossigee/provider-http/apis/disposablerequest/v1beta1"
	apisv1beta1 "github.com/rossigee/provider-http/apis/v1beta1"
	httpClient "github.com/rossigee/provider-http/internal/clients/http"
	datapatcher "github.com/rossigee/provider-http/internal/data-patcher"
	"github.com/rossigee/provider-http/internal/features"
	"github.com/rossigee/provider-http/internal/jq"
	json_util "github.com/rossigee/provider-http/internal/json"
	"github.com/rossigee/provider-http/internal/tracing"
	"github.com/rossigee/provider-http/internal/utils"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	errNotDisposableRequest              = "managed resource is not a DisposableRequest custom resource"
	errTrackPCUsage                      = "cannot track ProviderConfig usage"
	errNewHttpClient                     = "cannot create new Http client"
	errProviderNotRetrieved              = "provider could not be retrieved"
	errFailedToSendHttpDisposableRequest = "failed to send http request"
	errFailedUpdateStatusConditions      = "failed updating status conditions"
	ErrExpectedFormat                    = "JQ filter should return a boolean, but returned error: %s"
	errPatchFromReferencedSecret         = "cannot patch from referenced secret"
	errGetReferencedSecret               = "cannot get referenced secret"
	errCreateReferencedSecret            = "cannot create referenced secret"
	errPatchDataToSecret                 = "Warning, couldn't patch data from request to secret %s:%s:%s, error: %s"
	errConvertResToMap                   = "failed to convert response to map"
	errGetLatestVersion                  = "failed to get the latest version of the resource"
	errResponseFormat                    = "Response does not match the expected format, retries limit "
	errExtractCredentials                = "cannot extract credentials"
	errNoProviderConfig                  = "no providerConfig specified"
)

// Setup adds a controller that reconciles DisposableRequest managed resources.
func Setup(mgr ctrl.Manager, o controller.Options, timeout time.Duration) error {
	name := managed.ControllerName(v1beta1.DisposableRequestGroupKind)
	opts := []managed.ReconcilerOption{
		managed.WithExternalConnector(&connector{
			logger:          o.Logger,
			kube:            mgr.GetClient(),
			newHttpClientFn: httpClient.NewClient,
		}),
		managed.WithLogger(o.Logger.WithValues("controller", name)),
		managed.WithPollInterval(o.PollInterval),
		WithCustomPollIntervalHook(),
		managed.WithTimeout(timeout),
		managed.WithRecorder(event.NewAPIRecorder(mgr.GetEventRecorder(name))),
	}
	if o.Features.Enabled(features.EnableAlphaManagementPolicies) {
		opts = append(opts, managed.WithManagementPolicies())
	}
	r := managed.NewReconciler(mgr,
		resource.ManagedKind(v1beta1.DisposableRequestGroupVersionKind),
		opts...)

	return ctrl.NewControllerManagedBy(mgr).
		Named(name).
		WithOptions(o.ForControllerRuntime()).
		WithEventFilter(resource.DesiredStateChanged()).
		For(&v1beta1.DisposableRequest{}).
		Complete(ratelimiter.NewReconciler(name, r, o.GlobalRateLimiter))
}

type connector struct {
	logger          logging.Logger
	kube            client.Client
	newHttpClientFn func(log logging.Logger, timeout time.Duration, creds string) (httpClient.Client, error)
}

// Connect returns a new ExternalClient.
func (c *connector) Connect(ctx context.Context, mg resource.Managed) (managed.ExternalClient, error) {
	cr, ok := mg.(*v1beta1.DisposableRequest)
	if !ok {
		return nil, errors.New(errNotDisposableRequest)
	}

	l := c.logger.WithValues("disposableRequest", cr.Name)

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

type external struct {
	localKube client.Client
	logger    logging.Logger
	http      httpClient.Client
}

func (c *external) Observe(ctx context.Context, mg resource.Managed) (managed.ExternalObservation, error) {
	cr, ok := mg.(*v1beta1.DisposableRequest)
	if !ok {
		return managed.ExternalObservation{}, errors.New(errNotDisposableRequest)
	}
	_, span := tracing.StartSpanWithAttrs(ctx, "disposablerequest.observe", "DisposableRequest", cr.GetName(), "observe")
	defer span.End()

	if !cr.Status.Synced {
		return managed.ExternalObservation{
			ResourceExists: false,
		}, nil
	}

	// Get the latest version of the resource before updating
	if err := c.localKube.Get(ctx, types.NamespacedName{Name: cr.Name, Namespace: cr.Namespace}, cr); err != nil {
		return managed.ExternalObservation{}, errors.Wrap(err, errGetLatestVersion)
	}

	cr.Status.SetConditions(xpv1.Available())
	if err := c.localKube.Status().Update(ctx, cr); err != nil {
		return managed.ExternalObservation{}, errors.New(errFailedUpdateStatusConditions)
	}

	isUpToDate := !utils.ShouldRetry(cr.Spec.ForProvider.RollbackRetriesLimit, cr.Status.Failed) || utils.RetriesLimitReached(cr.Status.Failed, cr.Spec.ForProvider.RollbackRetriesLimit)

	// If shouldLoopInfinitely is true, the resource should never be considered up-to-date
	if cr.Spec.ForProvider.ShouldLoopInfinitely {
		if cr.Spec.ForProvider.RollbackRetriesLimit == nil {
			isUpToDate = false
		}
	}

	return managed.ExternalObservation{
		ResourceExists:    true,
		ResourceUpToDate:  isUpToDate,
		ConnectionDetails: nil,
	}, nil
}

func (c *external) deployAction(ctx context.Context, cr *v1beta1.DisposableRequest) error {
	sensitiveBody, err := datapatcher.PatchSecretsIntoString(ctx, c.localKube, cr.Spec.ForProvider.Body, c.logger)
	if err != nil {
		return err
	}

	sensitiveHeaders, err := datapatcher.PatchSecretsIntoHeaders(ctx, c.localKube, cr.Spec.ForProvider.Headers, c.logger)
	if err != nil {
		return err
	}

	bodyData := httpClient.Data{Encrypted: cr.Spec.ForProvider.Body, Decrypted: sensitiveBody}
	headersData := httpClient.Data{Encrypted: cr.Spec.ForProvider.Headers, Decrypted: sensitiveHeaders}
	details, err := c.sendHTTPRequest(ctx, cr.Spec.ForProvider.Method, cr.Spec.ForProvider.URL, bodyData, headersData, cr)

	sensitiveResponse := details.HttpResponse
	resource := &utils.RequestResource{
		Resource:       cr,
		RequestContext: ctx,
		HttpResponse:   details.HttpResponse,
		LocalClient:    c.localKube,
		HttpRequest:    details.HttpRequest,
	}

	// Get the latest version of the resource before updating
	if err := c.localKube.Get(ctx, types.NamespacedName{Name: cr.Name, Namespace: cr.Namespace}, cr); err != nil {
		return errors.Wrap(err, errGetLatestVersion)
	}

	if err != nil {
		setErr := resource.SetError(err)
		datapatcher.ApplyResponseDataToSecrets(ctx, c.localKube, c.logger, &resource.HttpResponse, cr.Spec.ForProvider.SecretInjectionConfigs, cr)
		if settingError := utils.SetRequestResourceStatus(*resource, setErr, resource.SetLastReconcileTime(), resource.SetRequestDetails()); settingError != nil {
			return errors.Wrap(settingError, utils.ErrFailedToSetStatus)
		}
		return err
	}

	if utils.IsHTTPError(resource.HttpResponse.StatusCode) {
		datapatcher.ApplyResponseDataToSecrets(ctx, c.localKube, c.logger, &resource.HttpResponse, cr.Spec.ForProvider.SecretInjectionConfigs, cr)
		if settingError := utils.SetRequestResourceStatus(*resource, resource.SetStatusCode(), resource.SetLastReconcileTime(), resource.SetHeaders(), resource.SetBody(), resource.SetRequestDetails(), resource.SetError(nil)); settingError != nil {
			return errors.Wrap(settingError, utils.ErrFailedToSetStatus)
		}

		return errors.Errorf(utils.ErrStatusCode, cr.Spec.ForProvider.Method, strconv.Itoa(resource.HttpResponse.StatusCode))
	}

	isExpectedResponse, err := c.isResponseAsExpected(cr, sensitiveResponse)
	if err != nil {
		return err
	}

	if isExpectedResponse {
		datapatcher.ApplyResponseDataToSecrets(ctx, c.localKube, c.logger, &resource.HttpResponse, cr.Spec.ForProvider.SecretInjectionConfigs, cr)
	} else {
		limit := utils.GetRollbackRetriesLimit(cr.Spec.ForProvider.RollbackRetriesLimit)
		return utils.SetRequestResourceStatus(*resource, resource.SetStatusCode(), resource.SetLastReconcileTime(), resource.SetHeaders(), resource.SetBody(),
			resource.SetError(errors.New(errResponseFormat+fmt.Sprint(limit))), resource.SetRequestDetails())
	}

	return utils.SetRequestResourceStatus(*resource, resource.SetStatusCode(), resource.SetLastReconcileTime(), resource.SetHeaders(), resource.SetBody(), resource.SetSynced(), resource.SetRequestDetails())
}

func (c *external) isResponseAsExpected(cr *v1beta1.DisposableRequest, res httpClient.HttpResponse) (bool, error) {
	// If no expected response is defined, consider it as expected.
	if cr.Spec.ForProvider.ExpectedResponse == "" {
		return true, nil
	}

	if cr.Status.Response.StatusCode == 0 {
		return false, nil
	}

	responseMap, err := json_util.StructToMap(res)
	if err != nil {
		return false, errors.Wrap(err, errConvertResToMap)
	}

	json_util.ConvertJSONStringsToMaps(&responseMap)

	isExpected, err := jq.ParseBool(cr.Spec.ForProvider.ExpectedResponse, responseMap)
	if err != nil {
		return false, errors.Errorf(ErrExpectedFormat, err.Error())
	}

	return isExpected, nil
}

func (c *external) Create(ctx context.Context, mg resource.Managed) (managed.ExternalCreation, error) {
	cr, ok := mg.(*v1beta1.DisposableRequest)
	if !ok {
		return managed.ExternalCreation{}, errors.New(errNotDisposableRequest)
	}
	_, span := tracing.StartSpanWithAttrs(ctx, "disposablerequest.create", "DisposableRequest", cr.GetName(), "create")
	defer span.End()

	if err := utils.IsRequestValid(cr.Spec.ForProvider.Method, cr.Spec.ForProvider.URL); err != nil {
		return managed.ExternalCreation{}, err
	}

	return managed.ExternalCreation{}, errors.Wrap(c.deployAction(ctx, cr), errFailedToSendHttpDisposableRequest)
}

func (c *external) Update(ctx context.Context, mg resource.Managed) (managed.ExternalUpdate, error) {
	cr, ok := mg.(*v1beta1.DisposableRequest)
	if !ok {
		return managed.ExternalUpdate{}, errors.New(errNotDisposableRequest)
	}
	_, span := tracing.StartSpanWithAttrs(ctx, "disposablerequest.update", "DisposableRequest", cr.GetName(), "update")
	defer span.End()

	if err := utils.IsRequestValid(cr.Spec.ForProvider.Method, cr.Spec.ForProvider.URL); err != nil {
		return managed.ExternalUpdate{}, err
	}

	return managed.ExternalUpdate{}, errors.Wrap(c.deployAction(ctx, cr), errFailedToSendHttpDisposableRequest)
}

func (c *external) Delete(ctx context.Context, mg resource.Managed) (managed.ExternalDelete, error) {
	_, span := tracing.StartSpanWithAttrs(ctx, "disposablerequest.delete", "DisposableRequest", mg.GetName(), "delete")
	defer span.End()

	return managed.ExternalDelete{}, nil
}

func (c *external) Disconnect(ctx context.Context) error {
	// Nothing to disconnect for HTTP client
	return nil
}

// WithCustomPollIntervalHook returns a managed.ReconcilerOption that sets a custom poll interval based on the DisposableRequest spec.
func WithCustomPollIntervalHook() managed.ReconcilerOption {
	return managed.WithPollIntervalHook(func(mg resource.Managed, pollInterval time.Duration) time.Duration {
		defaultPollInterval := 30 * time.Second

		cr, ok := mg.(*v1beta1.DisposableRequest)
		if !ok {
			return defaultPollInterval
		}

		if cr.Spec.ForProvider.NextReconcile == nil {
			return defaultPollInterval
		}

		// Calculate next reconcile time based on NextReconcile duration
		nextReconcileDuration := cr.Spec.ForProvider.NextReconcile.Duration
		lastReconcileTime := cr.Status.LastReconcileTime.Time
		nextReconcileTime := lastReconcileTime.Add(nextReconcileDuration)

		// Determine if the current time is past the next reconcile time
		now := time.Now()
		if now.Before(nextReconcileTime) {
			// If not yet time to reconcile, calculate remaining time
			return nextReconcileTime.Sub(now)
		}

		// Default poll interval if the next reconcile time is in the past
		return defaultPollInterval
	})
}

// sendHTTPRequest sends HTTP request using the appropriate method based on TLS configuration
func (c *external) sendHTTPRequest(ctx context.Context, method string, url string, body httpClient.Data, headers httpClient.Data, cr *v1beta1.DisposableRequest) (httpClient.HttpDetails, error) {
	// Use new TLS-aware method if TLS configuration is provided
	if cr.Spec.ForProvider.TLSConfig != nil {
		return c.http.SendRequestWithTLS(ctx, method, url, body, headers, cr.Spec.ForProvider.TLSConfig)
	}

	// Fall back to old method for backward compatibility
	return c.http.SendRequest(ctx, method, url, body, headers, cr.Spec.ForProvider.InsecureSkipTLSVerify)
}
