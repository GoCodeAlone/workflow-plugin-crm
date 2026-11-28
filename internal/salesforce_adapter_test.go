package internal

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	sfprovider "github.com/GoCodeAlone/workflow-plugin-salesforce/salesforce"
)

func TestSalesforceAdapterDirectToken(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"default", "", "v63.0"},
		{"numeric", "64.0", "v64.0"},
		{"prefixed", "v64.0", "v64.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var adapter salesforceAdapter
			err := adapter.Connect(context.Background(), ProviderConfig{
				AccessToken: "synthetic-token", InstanceURL: "https://crm.invalid/", APIVersion: tc.input,
			})
			if err != nil {
				t.Fatal(err)
			}
			if adapter.instanceURL != "https://crm.invalid" || adapter.accessToken != "synthetic-token" || adapter.apiVersion != tc.want {
				t.Fatalf("unexpected adapter configuration: instance=%q version=%q", adapter.instanceURL, adapter.apiVersion)
			}
		})
	}
}

func TestSalesforceAdapterMissingInstance(t *testing.T) {
	var adapter salesforceAdapter
	err := adapter.Connect(context.Background(), ProviderConfig{AccessToken: "synthetic-token"})
	if err == nil || !strings.Contains(err.Error(), "instanceURL is required") {
		t.Fatalf("expected missing instance error, got %v", err)
	}
}

// These cases call the real Salesforce provider and fail before any transport.
func TestSalesforceAdapterDelegatedAuthErrors(t *testing.T) {
	for _, tc := range []struct{ name, authType, want string }{
		{"missing", "", "no valid authentication configuration"},
		{"unsupported", "unsupported-test-auth", "unsupported auth type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var adapter salesforceAdapter
			err := adapter.Connect(context.Background(), ProviderConfig{AuthType: tc.authType})
			if err == nil || !strings.Contains(err.Error(), "crm/salesforce: auth failed:") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected delegated provider error %q, got %v", tc.want, err)
			}
		})
	}
}

func TestSalesforceAdapterGetRecord(t *testing.T) {
	var adapter salesforceAdapter
	if err := adapter.Connect(context.Background(), ProviderConfig{
		AccessToken: "synthetic-token", InstanceURL: "https://crm.invalid/",
	}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	adapter.httpClient.Transport = salesforceTestTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != http.MethodGet || req.URL.String() != "https://crm.invalid/services/data/v63.0/sobjects/Account/example" {
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
		}
		if req.Header.Get("Authorization") != "Bearer synthetic-token" || req.Header.Get("Accept") != "application/json" {
			t.Fatal("missing expected request headers")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"Id":"example","Name":"Fixture"}`))}, nil
	})
	got, err := adapter.GetRecord(context.Background(), "Account", "example")
	if err != nil || calls != 1 || got["Id"] != "example" || got["Name"] != "Fixture" {
		t.Fatalf("unexpected record result: %#v, calls=%d, error=%v", got, calls, err)
	}
}

func TestSalesforceAdapterRequestContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	adapter := salesforceAdapter{instanceURL: "https://crm.invalid", apiVersion: "v63.0", httpClient: &http.Client{}}
	adapter.httpClient.Transport = salesforceTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.Context() != ctx {
			t.Fatal("request did not preserve caller context")
		}
		return nil, req.Context().Err()
	})
	_, err := adapter.GetLimits(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

// Direct-token adapter setup bypasses NewProvider. This separately checks the
// dependency's client/token API after explicit Connect, whose token authenticator
// uses the supplied token locally. It does not assert that NewProvider alone
// initializes the client, or validate successful delegated OAuth authentication.
func TestSalesforceProviderConnectedClientContract(t *testing.T) {
	provider, err := sfprovider.NewProvider(context.Background(), sfprovider.Config{
		AuthType: "access_token", AccessToken: "synthetic-token", InstanceURL: "https://crm.invalid", APIVersion: "v63.0",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.Client.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if provider.Client.InstanceURL() != "https://crm.invalid" {
		t.Fatalf("unexpected instance URL: %q", provider.Client.InstanceURL())
	}
	token := provider.Client.GetToken()
	if token == nil || token.AccessToken != "synthetic-token" {
		t.Fatal("provider did not expose the configured token")
	}
}

type salesforceTestTransport func(*http.Request) (*http.Response, error)

func (f salesforceTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
