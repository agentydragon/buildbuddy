package interceptors_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/buildbuddy-io/buildbuddy/server/http/interceptors"
	"github.com/buildbuddy-io/buildbuddy/server/http/protolet"
	"github.com/buildbuddy-io/buildbuddy/server/interfaces"
	"github.com/buildbuddy-io/buildbuddy/server/testutil/testauth"
	"github.com/buildbuddy-io/buildbuddy/server/testutil/testenv"
	"github.com/buildbuddy-io/buildbuddy/server/util/authutil"
	"github.com/buildbuddy-io/buildbuddy/server/util/status"
	"github.com/buildbuddy-io/buildbuddy/server/util/testing/flags"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	apipb "github.com/buildbuddy-io/buildbuddy/proto/api/v1"
	bbspb "github.com/buildbuddy-io/buildbuddy/proto/buildbuddy_service"
	cappb "github.com/buildbuddy-io/buildbuddy/proto/capability"
	inpb "github.com/buildbuddy-io/buildbuddy/proto/invocation"
	httpinterceptors "github.com/buildbuddy-io/buildbuddy/server/http/interceptors"
)

type fakeQuotaManager struct {
	interfaces.QuotaManager

	mu             sync.Mutex
	calls          []string
	denyNamespaces map[string]error
}

func (f *fakeQuotaManager) Allow(ctx context.Context, namespace string, quantity int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, namespace)
	return f.denyNamespaces[namespace]
}

func (f *fakeQuotaManager) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

type fakeProtoletAPI struct {
	apipb.UnimplementedApiServiceServer
	getInvocation func(context.Context, *apipb.GetInvocationRequest) (*apipb.GetInvocationResponse, error)
}

func (f *fakeProtoletAPI) GetInvocation(ctx context.Context, req *apipb.GetInvocationRequest) (*apipb.GetInvocationResponse, error) {
	if f.getInvocation != nil {
		return f.getInvocation(ctx, req)
	}
	return &apipb.GetInvocationResponse{}, nil
}

type fakeProtoletBuildBuddyService struct {
	bbspb.UnimplementedBuildBuddyServiceServer
	searchInvocation func(context.Context, *inpb.SearchInvocationRequest) (*inpb.SearchInvocationResponse, error)
}

func (f *fakeProtoletBuildBuddyService) SearchInvocation(ctx context.Context, req *inpb.SearchInvocationRequest) (*inpb.SearchInvocationResponse, error) {
	if f.searchInvocation != nil {
		return f.searchInvocation(ctx, req)
	}
	return &inpb.SearchInvocationResponse{}, nil
}

func newTestEnv(t *testing.T) *testenv.TestEnv {
	t.Helper()
	return testenv.GetTestEnv(t)
}

func TestRedirectIfNotForwardedHTTPS(t *testing.T) {
	flags.Set(t, "ssl.upgrade_insecure", true)

	tests := []struct {
		name            string
		route           string
		expectedCode    int
		expectedHeaders http.Header
		setup           func(*http.Request)
	}{
		{
			name:            "https request",
			route:           "/foo",
			expectedCode:    http.StatusOK,
			expectedHeaders: http.Header{},
			setup: func(req *http.Request) {
				req.Header.Set("X-Forwarded-Proto", "https")
			},
		},
		{
			name:         "http request with X-Forwarded-Proto header",
			route:        "/foo",
			expectedCode: http.StatusMovedPermanently,
			expectedHeaders: http.Header{
				"Location": []string{"https://example.com/foo"},
			},
			setup: func(req *http.Request) {
				req.Header.Set("X-Forwarded-Proto", "http")
			},
		},
		{
			name:         "http request without X-Forwarded-Proto header",
			route:        "/foo",
			expectedCode: http.StatusMovedPermanently,
			expectedHeaders: http.Header{
				"Location": []string{"https://example.com/foo"},
			},
			setup: func(req *http.Request) {
				req.Header.Del("X-Forwarded-Proto")
			},
		},
		{
			name:            "healthcheck request without X-Forwarded-Proto header",
			route:           "/health",
			expectedCode:    http.StatusOK,
			expectedHeaders: http.Header{},
			setup: func(req *http.Request) {
				req.Header.Del("X-Forwarded-Proto")
				req.Header.Set("User-Agent", "GoogleHC/1.0")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", tt.route, nil)
			if tt.setup != nil {
				tt.setup(req)
			}

			rr := httptest.NewRecorder()
			httpinterceptors.RedirectIfNotForwardedHTTPS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, r.Header)
			})).ServeHTTP(rr, req)

			require.Equal(t, tt.expectedCode, rr.Code)

			for headerName, expectedValues := range tt.expectedHeaders {
				assert.Equal(t, expectedValues, rr.Header().Values(headerName))
			}
		})
	}
}

func TestBasicMIMETypeFromExtension(t *testing.T) {
	for _, tc := range []struct {
		ext      string
		expected string
	}{
		{".png", "image/png"},
		{".jpg", "image/jpeg"},
		{".jpeg", "image/jpeg"},
		{".webm", "video/webm"},
		{".svg", "application/octet-stream"},
		{".js", "application/octet-stream"},
		{".pdf", "application/octet-stream"},
	} {
		assert.Equal(t, tc.expected, httpinterceptors.BasicMIMETypeFromExtension(tc.ext))
	}
}

func TestWrapAuthenticatedExternalProtoletHandler_AppliesQuotaToAPIProtolets(t *testing.T) {
	const quotaKey = "rpc:/api.v1.ApiService/GetInvocation"

	for _, testCase := range []struct {
		name           string
		denyNamespaces map[string]error
		wantStatus     int
		wantCalled     bool
	}{
		{
			name:       "allowed",
			wantStatus: http.StatusOK,
			wantCalled: true,
		},
		{
			name: "quota exceeded",
			denyNamespaces: map[string]error{
				quotaKey: status.ResourceExhaustedError("quota exceeded"),
			},
			wantStatus: http.StatusTooManyRequests,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			env := newTestEnv(t)
			authenticator := testauth.NewTestAuthenticator(t, map[string]interfaces.UserInfo{
				"developer-key": &testauth.TestUser{
					UserID:        "developer-key",
					GroupID:       "GROUP1",
					AllowedGroups: []string{"GROUP1"},
					GroupMemberships: []*interfaces.GroupMembership{{
						GroupID:      "GROUP1",
						Capabilities: []cappb.Capability{cappb.Capability_CACHE_WRITE},
					}},
					Capabilities: []cappb.Capability{cappb.Capability_CACHE_WRITE},
				},
			})
			env.SetAuthenticator(authenticator)
			qm := &fakeQuotaManager{denyNamespaces: testCase.denyNamespaces}
			env.SetQuotaManager(qm)

			called := false
			handlers, err := protolet.GenerateHTTPHandlers("/api/v1/", "api.v1", &fakeProtoletAPI{
				getInvocation: func(ctx context.Context, req *apipb.GetInvocationRequest) (*apipb.GetInvocationResponse, error) {
					called = true
					return &apipb.GetInvocationResponse{}, nil
				},
			}, grpc.NewServer())
			require.NoError(t, err)

			mux := http.NewServeMux()
			mux.Handle("/api/v1/", httpinterceptors.WrapAuthenticatedExternalProtoletHandler(env, handlers))

			req := httptest.NewRequest(http.MethodPost, "/api/v1/GetInvocation", strings.NewReader(`{"selector":{"invocationId":"inv-1"}}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(authutil.APIKeyHeader, "developer-key")

			rsp := httptest.NewRecorder()
			mux.ServeHTTP(rsp, req)

			require.Equal(t, testCase.wantStatus, rsp.Code)
			require.Equal(t, testCase.wantCalled, called)
			require.Equal(t, []string{quotaKey}, qm.Calls())
		})
	}
}

func TestWrapAuthenticatedExternalProtoletHandler_AppliesQuotaToBuildBuddyServiceProtolets(t *testing.T) {
	const quotaKey = "rpc:/buildbuddy.service.BuildBuddyService/SearchInvocation"

	for _, testCase := range []struct {
		name           string
		denyNamespaces map[string]error
		wantStatus     int
		wantCalled     bool
	}{
		{
			name:       "allowed",
			wantStatus: http.StatusOK,
			wantCalled: true,
		},
		{
			name: "quota exceeded",
			denyNamespaces: map[string]error{
				quotaKey: status.ResourceExhaustedError("quota exceeded"),
			},
			wantStatus: http.StatusTooManyRequests,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			env := newTestEnv(t)
			env.SetAuthenticator(testauth.NewTestAuthenticator(t, testauth.TestUsers("USER1", "GROUP1")))
			qm := &fakeQuotaManager{denyNamespaces: testCase.denyNamespaces}
			env.SetQuotaManager(qm)

			called := false
			handlers, err := protolet.GenerateHTTPHandlers(interceptors.BuildBuddyServicePathPrefix, "buildbuddy.service", &fakeProtoletBuildBuddyService{
				searchInvocation: func(ctx context.Context, req *inpb.SearchInvocationRequest) (*inpb.SearchInvocationResponse, error) {
					called = true
					return &inpb.SearchInvocationResponse{}, nil
				},
			}, grpc.NewServer())
			require.NoError(t, err)

			mux := http.NewServeMux()
			mux.Handle(httpinterceptors.BuildBuddyServicePathPrefix, httpinterceptors.WrapAuthenticatedExternalProtoletHandler(env, handlers))

			// The UI hits the protolet route `/rpc/BuildBuddyService/...`, even
			// though the canonical RPC name is `/buildbuddy.service.BuildBuddyService/...`.
			req := httptest.NewRequest(http.MethodPost, "/rpc/BuildBuddyService/SearchInvocation", strings.NewReader(`{}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(authutil.APIKeyHeader, "USER1")

			rsp := httptest.NewRecorder()
			mux.ServeHTTP(rsp, req)

			require.Equal(t, testCase.wantStatus, rsp.Code)
			require.Equal(t, testCase.wantCalled, called)
			require.Equal(t, []string{quotaKey}, qm.Calls())
		})
	}
}

func TestWrapAuthenticatedExternalAPIRPCHandler_AppliesQuota(t *testing.T) {
	const quotaKey = "rpc:/api.v1.ApiService/GetFile"

	for _, testCase := range []struct {
		name           string
		denyNamespaces map[string]error
		wantStatus     int
		wantCalled     bool
	}{
		{
			name:       "allowed",
			wantStatus: http.StatusOK,
			wantCalled: true,
		},
		{
			name: "quota exceeded",
			denyNamespaces: map[string]error{
				quotaKey: status.ResourceExhaustedError("quota exceeded"),
			},
			wantStatus: http.StatusTooManyRequests,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			env := newTestEnv(t)
			authenticator := testauth.NewTestAuthenticator(t, map[string]interfaces.UserInfo{
				"developer-key": &testauth.TestUser{
					UserID:        "developer-key",
					GroupID:       "GROUP1",
					AllowedGroups: []string{"GROUP1"},
					GroupMemberships: []*interfaces.GroupMembership{{
						GroupID:      "GROUP1",
						Capabilities: []cappb.Capability{cappb.Capability_CACHE_WRITE},
					}},
					Capabilities: []cappb.Capability{cappb.Capability_CACHE_WRITE},
				},
			})
			env.SetAuthenticator(authenticator)
			qm := &fakeQuotaManager{denyNamespaces: testCase.denyNamespaces}
			env.SetQuotaManager(qm)

			called := false
			handler := httpinterceptors.WrapAuthenticatedExternalAPIRPCHandler(env, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				w.WriteHeader(http.StatusOK)
			}))

			req := httptest.NewRequest(http.MethodPost, "/api/v1/GetFile", nil)
			req.Header.Set(authutil.APIKeyHeader, "developer-key")

			rsp := httptest.NewRecorder()
			handler.ServeHTTP(rsp, req)

			require.Equal(t, testCase.wantStatus, rsp.Code)
			require.Equal(t, testCase.wantCalled, called)
			require.Equal(t, []string{quotaKey}, qm.Calls())
		})
	}
}
