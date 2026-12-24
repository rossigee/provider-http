package utils

import (
	"context"
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/test"
	"github.com/google/go-cmp/cmp"
	"github.com/pkg/errors"
	v1beta1_disposable "github.com/rossigee/provider-http/apis/disposablerequest/v1beta1"
	v1beta1_request "github.com/rossigee/provider-http/apis/request/v1beta1"
	httpClient "github.com/rossigee/provider-http/internal/clients/http"
)

var (
	errBoom = errors.New("boom")
)

var (
	testPostMapping = v1beta1_request.Mapping{
		Method: "POST",
		Body:   "{ username: .payload.body.username, email: .payload.body.email }",
		URL:    ".payload.baseUrl",
	}

	testPutMapping = v1beta1_request.Mapping{
		Method: "PUT",
		Body:   "{ username: \"john_doe_new_username\" }",
		URL:    "(.payload.baseUrl + \"/\" + .response.body.id)",
	}

	testGetMapping = v1beta1_request.Mapping{
		Method: "GET",
		URL:    "(.payload.baseUrl + \"/\" + .response.body.id)",
	}

	testDeleteMapping = v1beta1_request.Mapping{
		Method: "DELETE",
		URL:    "(.payload.baseUrl + \"/\" + .response.body.id)",
	}
)

var (
	testDisposableForProvider = v1beta1_disposable.DisposableRequestParameters{
		Body:   "{\"key1\": \"value1\"}",
		URL:    "http://example",
		Method: "GET",
	}

	testDisposableCr = &v1beta1_disposable.DisposableRequest{
		Spec: v1beta1_disposable.DisposableRequestSpec{
			ForProvider: testDisposableForProvider,
		},
	}

	testDisposableResource = RequestResource{
		Resource:       testDisposableCr,
		RequestContext: context.Background(),
		HttpResponse: httpClient.HttpResponse{
			StatusCode: 200,
			Body:       `{"id":"123","username":"john_doe"}`,
		},
		LocalClient: &test.MockClient{
			MockStatusUpdate: test.NewMockSubResourceUpdateFn(nil),
		},
	}
)

var (
	testRequestForProvider = v1beta1_request.RequestParameters{
		Payload: v1beta1_request.Payload{
			Body:    "{\"username\": \"john_doe\", \"email\": \"john.doe@example.com\"}",
			BaseUrl: "https://api.example.com/users",
		},
		Mappings: []v1beta1_request.Mapping{
			testPostMapping,
			testGetMapping,
			testPutMapping,
			testDeleteMapping,
		},
	}

	testRequestCr = &v1beta1_request.Request{
		Spec: v1beta1_request.RequestSpec{
			ForProvider: testRequestForProvider,
		},
		Status: v1beta1_request.RequestStatus{
			Failed: int32(3),
		},
	}

	testRequestResource = RequestResource{
		Resource:       testRequestCr,
		RequestContext: context.Background(),
		HttpResponse: httpClient.HttpResponse{
			StatusCode: 200,
			Body:       `{"ids":"123","username":"john_doe"}`,
		},
		HttpRequest: httpClient.HttpRequest{
			Method: "GET",
			URL:    "https://example",
		},
		LocalClient: &test.MockClient{
			MockStatusUpdate: test.NewMockSubResourceUpdateFn(nil),
		},
	}
)

func Test_SetRequestResourceStatus(t *testing.T) {
	type args struct {
		rr          RequestResource
		statusFuncs []SetRequestStatusFunc
	}
	type want struct {
		failures int32
		err      error
	}
	cases := map[string]struct {
		args args
		want want
	}{
		"Success": {
			args: args{
				rr: testRequestResource,
				statusFuncs: []SetRequestStatusFunc{
					testRequestResource.SetBody(),
					testRequestResource.SetRequestDetails(),
					testRequestResource.SetHeaders(),
					testRequestResource.SetStatusCode(),
					testRequestResource.ResetFailures(),
					testRequestResource.SetCache(),
				},
			},
			want: want{
				failures: 0,
				err:      nil,
			},
		},
		"SetError": {
			args: args{
				rr: testRequestResource,
				statusFuncs: []SetRequestStatusFunc{
					testRequestResource.SetBody(),
					testRequestResource.SetRequestDetails(),
					testRequestResource.SetHeaders(),
					testRequestResource.SetStatusCode(),
					testRequestResource.ResetFailures(),
					testRequestResource.SetCache(),
					testRequestResource.SetError(errBoom),
				},
			},
			want: want{
				failures: 1,
				err:      nil,
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			gotErr := SetRequestResourceStatus(tc.args.rr, tc.args.statusFuncs...)
			if diff := cmp.Diff(tc.want.err, gotErr, test.EquateErrors()); diff != "" {
				t.Fatalf("SetRequestResourceStatus(...): -want error, +got error: %s", diff)
			}

			if diff := cmp.Diff(tc.args.rr.HttpResponse.Body, testRequestCr.Status.Response.Body); diff != "" {
				t.Fatalf("SetRequestResourceStatus(...): -want response body, +got response body: %s", diff)
			}

			if diff := cmp.Diff(tc.args.rr.HttpResponse.Headers, testRequestCr.Status.Response.Headers); diff != "" {
				t.Fatalf("SetRequestResourceStatus(...): -want response headers, +got response headers: %s", diff)
			}

			if diff := cmp.Diff(tc.args.rr.HttpResponse.StatusCode, testRequestCr.Status.Response.StatusCode); diff != "" {
				t.Fatalf("SetRequestResourceStatus(...): -want response status code, +got response status code: %s", diff)
			}

			if diff := cmp.Diff(tc.args.rr.HttpResponse.StatusCode, testRequestCr.Status.Cache.Response.StatusCode); diff != "" {
				t.Fatalf("SetRequestResourceStatus(...): -want cache status code, +got cahce status code: %s", diff)
			}

			if diff := cmp.Diff(tc.args.rr.HttpResponse.Body, testRequestCr.Status.Cache.Response.Body); diff != "" {
				t.Fatalf("SetRequestResourceStatus(...): -want cache body, +got cahce body: %s", diff)
			}

			if diff := cmp.Diff(tc.args.rr.HttpResponse.Headers, testRequestCr.Status.Cache.Response.Headers); diff != "" {
				t.Fatalf("SetRequestResourceStatus(...): -want cache headers, +got cahce headers: %s", diff)
			}

			if diff := cmp.Diff(tc.want.failures, testRequestCr.Status.Failed); diff != "" {
				t.Fatalf("SetRequestResourceStatus(...): -want failures amount, +got failures amount: %s", diff)
			}

			if diff := cmp.Diff(tc.args.rr.HttpRequest.Method, testRequestCr.Status.RequestDetails.Method); diff != "" {
				t.Fatalf("SetRequestResourceStatus(...): -want request method, +got request method: %s", diff)
			}

			if diff := cmp.Diff(tc.args.rr.HttpRequest.URL, testRequestCr.Status.RequestDetails.URL); diff != "" {
				t.Fatalf("SetRequestResourceStatus(...): -want request url, +got request url: %s", diff)
			}
		})
	}
}

func Test_DisposableRequest_SetRequestResourceStatus(t *testing.T) {
	type args struct {
		rr          RequestResource
		statusFuncs []SetRequestStatusFunc
	}
	type want struct {
		err      error
		failures int32
	}
	cases := map[string]struct {
		args args
		want want
	}{
		"Success": {
			args: args{
				rr: testDisposableResource,
				statusFuncs: []SetRequestStatusFunc{
					testDisposableResource.SetBody(),
					testDisposableResource.SetHeaders(),
					testDisposableResource.SetStatusCode(),
					testDisposableResource.SetSynced(),
				},
			},
			want: want{
				failures: 0,
				err:      nil,
			},
		},
		"SetError": {
			args: args{
				rr: testDisposableResource,
				statusFuncs: []SetRequestStatusFunc{
					testDisposableResource.SetError(errBoom),
					testDisposableResource.SetBody(),
					testDisposableResource.SetHeaders(),
					testDisposableResource.SetStatusCode(),
				},
			},
			want: want{
				failures: int32(1),
				err:      nil,
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			gotErr := SetRequestResourceStatus(tc.args.rr, tc.args.statusFuncs...)
			if diff := cmp.Diff(tc.want.err, gotErr, test.EquateErrors()); diff != "" {
				t.Fatalf("SetRequestResourceStatus(...): -want error, +got error: %s", diff)
			}

			if diff := cmp.Diff(tc.args.rr.HttpResponse.Body, testDisposableCr.Status.Response.Body); diff != "" {
				t.Fatalf("SetRequestResourceStatus(...): -want response body, +got response body: %s", diff)
			}

			if diff := cmp.Diff(tc.args.rr.HttpResponse.Headers, testDisposableCr.Status.Response.Headers); diff != "" {
				t.Fatalf("SetRequestResourceStatus(...): -want response headers, +got response headers: %s", diff)
			}

			if diff := cmp.Diff(tc.args.rr.HttpResponse.StatusCode, testDisposableCr.Status.Response.StatusCode); diff != "" {
				t.Fatalf("SetRequestResourceStatus(...): -want response status code, +got response status code: %s", diff)
			}

			if diff := cmp.Diff(true, testDisposableCr.Status.Synced); diff != "" {
				t.Fatalf("SetRequestResourceStatus(...): -want synced, +got synced: %s", diff)
			}

			if diff := cmp.Diff(tc.want.failures, testDisposableCr.Status.Failed); diff != "" {
				t.Fatalf("SetRequestResourceStatus(...): -want failures, +got failures: %s", diff)
			}
		})
	}
}

func TestSetHeadersRedactsSensitive(t *testing.T) {
	cr := &v1beta1_request.Request{}
	rr := RequestResource{
		Resource: cr,
		HttpResponse: httpClient.HttpResponse{
			Headers: map[string][]string{
				"Content-Type":        {"application/json"},
				"Set-Cookie":          {"sid=secret"},
				"Authorization":       {"Bearer tok"},
				"Proxy-Authorization": {"Basic x"},
				"WWW-Authenticate":    {"Bearer"},
			},
		},
	}
	rr.SetHeaders()()
	got := cr.Status.Response.Headers
	if _, ok := got["Content-Type"]; !ok {
		t.Fatalf("Content-Type was dropped: %v", got)
	}
	for _, k := range []string{"Set-Cookie", "Authorization", "Proxy-Authorization", "WWW-Authenticate"} {
		if _, ok := got[k]; ok {
			t.Errorf("sensitive header %q was persisted: %v", k, got)
		}
	}
}
