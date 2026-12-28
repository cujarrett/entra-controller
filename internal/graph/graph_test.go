package graph

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

const testID = "11111111-1111-1111-1111-111111111111"

func newClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Client{
		Token:       func(context.Context) (string, error) { return "secret-token", nil },
		PrincipalID: testID,
		BaseURL:     srv.URL,
	}
}

func TestCreateSetsOwnerAndSafeSettings(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-token" {
			t.Error("the call carried no token")
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["signInAudience"] != "AzureADMyOrg" {
			t.Errorf("signInAudience = %v, want this tenant only", body["signInAudience"])
		}
		if got := body["tags"].([]any)[0]; got != "entra-controller-owner:test/guest-a/api" {
			t.Errorf("tag = %v", got)
		}
		if got := body["owners@odata.bind"].([]any)[0].(string); !strings.HasSuffix(got, "/directoryObjects/"+testID) {
			t.Errorf("owner = %v", got)
		}
		body["id"], body["appId"] = testID, testID
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(body)
	})
	want := App{DisplayName: "platform-guest-a-api", IdentifierURI: "api://t/a", Owner: "test/guest-a/api"}
	got, err := c.Create(context.Background(), want)
	if err != nil {
		t.Fatal(err)
	}
	if got.Owner != want.Owner || !got.Matches(want) {
		t.Errorf("got %+v", got)
	}
}

func TestBadObjectIDNeverReachesGraph(t *testing.T) {
	c := newClient(t, func(http.ResponseWriter, *http.Request) { t.Error("a bad ID reached Graph") })
	for _, id := range []string{"", "../users/x", testID + "/owners"} {
		if _, err := c.Get(context.Background(), id); err == nil {
			t.Errorf("Get(%q) returned no error", id)
		}
		if err := c.Update(context.Background(), id, App{}); err == nil {
			t.Errorf("Update(%q) returned no error", id)
		}
		if err := c.Delete(context.Background(), id); err == nil {
			t.Errorf("Delete(%q) returned no error", id)
		}
	}
}

func TestOwnerNeedsExactlyOneTag(t *testing.T) {
	for name, tc := range map[string]struct {
		tags []string
		want string
	}{
		"none": {[]string{"other"}, ""},
		"one":  {[]string{"other", ownerTagPrefix + "a"}, "a"},
		"two":  {[]string{ownerTagPrefix + "a", ownerTagPrefix + "b"}, ""},
	} {
		if got := ownerOf(tc.tags); got != tc.want {
			t.Errorf("%s: owner = %q, want %q", name, got, tc.want)
		}
	}
}

func TestGetReportsAddedAccessAndOwners(t *testing.T) {
	owners := `{"value":[{"id":"` + testID + `"}]}`
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/owners"):
			_, _ = w.Write([]byte(owners))
		case strings.HasSuffix(r.URL.Path, "/federatedIdentityCredentials"):
			_, _ = w.Write([]byte(`{"value":[{"id":"x"}]}`))
		default:
			_, _ = w.Write([]byte(`{"id":"` + testID + `","tags":["` + ownerTagPrefix + `a"],
				"signInAudience":"AzureADMultipleOrgs","identifierUris":["api://a"],
				"api":{"requestedAccessTokenVersion":2,"oauth2PermissionScopes":[{}]},
				"web":{"redirectUris":["https://x"]},"spa":{"redirectUris":[]},"passwordCredentials":[{"keyId":"x"}]}`))
		}
	})
	got, err := c.Get(context.Background(), testID)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"client secret", "redirect URI", "delegated scope", "federated credential"}
	if !slices.Equal(got.Unexpected, want) || !got.Drifted || !got.SoleOwner {
		t.Errorf("got %+v, want %v, drift and a sole owner", got, want)
	}

	for name, body := range map[string]string{
		"no owner":    `{"value":[]}`,
		"other owner": `{"value":[{"id":"22222222-2222-2222-2222-222222222222"}]}`,
		"two owners":  `{"value":[{"id":"` + testID + `"},{"id":"22222222-2222-2222-2222-222222222222"}]}`,
		"more pages":  `{"value":[{"id":"` + testID + `"}],"@odata.nextLink":"x"}`,
	} {
		owners = body
		got, err := c.Get(context.Background(), testID)
		if err != nil {
			t.Fatal(err)
		}
		if got.SoleOwner {
			t.Errorf("%s: SoleOwner is true", name)
		}
	}
}

func TestErrorsLeaveOutTheResponseBody(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"code":"TooManyRequests","message":"private detail"}}`))
	})
	_, err := c.Find(context.Background(), "api://a")
	var refused *Error
	if !errors.As(err, &refused) || refused.RetryAfter != 7*time.Second {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "private") {
		t.Errorf("the error leaks the body: %v", err)
	}
}

func TestTokenIsNotSentAcrossARedirect(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the client followed a redirect")
	}))
	defer other.Close()
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL, http.StatusFound) })
	if _, err := c.Get(context.Background(), testID); err == nil {
		t.Error("a redirect counted as success")
	}
}
