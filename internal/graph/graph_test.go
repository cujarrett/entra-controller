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
		ClientID:    testID,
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
		if err := c.SetRoles(context.Background(), id, nil); err == nil {
			t.Errorf("SetRoles(%q) returned no error", id)
		}
		if err := c.Update(context.Background(), id, App{}); err == nil {
			t.Errorf("Update(%q) returned no error", id)
		}
		if err := c.Delete(context.Background(), &App{ObjectID: id}); err == nil {
			t.Errorf("Delete(%q) returned no error", id)
		}
	}
}

func TestDeleteTakesTheServicePrincipalFirst(t *testing.T) {
	var calls []string
	status := http.StatusNoContent
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		w.WriteHeader(status)
	})
	app := &App{ObjectID: testID, PrincipalID: otherID}
	if err := c.Delete(context.Background(), app); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0] != "DELETE /servicePrincipals/"+otherID || calls[1] != "DELETE /applications/"+testID {
		t.Errorf("calls = %v", calls)
	}

	// The app stays while its service principal does, so the next try can still find both.
	calls, status = nil, http.StatusNotFound
	app.PrincipalID = otherID
	if err := c.Delete(context.Background(), app); err == nil || len(calls) != 1 {
		t.Errorf("err = %v, calls = %v", err, calls)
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
		if got := (&Client{ClientID: testID}).ownerOf(testID, tc.tags); got != tc.want {
			t.Errorf("%s: owner = %q, want %q", name, got, tc.want)
		}
	}
}

func TestGetReportsAddedAccessAndOwners(t *testing.T) {
	owners := `{"value":[{"id":"` + testID + `"}]}`
	required, createdBy := "true", testID
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/owners"):
			_, _ = w.Write([]byte(owners))
		case strings.HasSuffix(r.URL.Path, "/federatedIdentityCredentials"):
			_, _ = w.Write([]byte(`{"value":[{"name":"added"}]}`))
		case strings.HasPrefix(r.URL.Path, "/servicePrincipals("):
			_, _ = w.Write([]byte(`{"id":"` + testID + `","appRoleAssignmentRequired":` + required + `,"passwordCredentials":[{"keyId":"x"}]}`))
		default:
			_, _ = w.Write([]byte(`{"id":"` + testID + `","appId":"` + testID + `","createdByAppId":"` + createdBy + `","tags":["` + ownerTagPrefix + `a"],
				"signInAudience":"AzureADMultipleOrgs","identifierUris":["api://a"],
				"api":{"requestedAccessTokenVersion":2,"oauth2PermissionScopes":[{}]},
				"web":{"redirectUris":["https://x"]},"spa":{"redirectUris":[]},"passwordCredentials":[{"keyId":"x"}]}`))
		}
	})
	got, err := c.Get(context.Background(), testID)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"client secret", "redirect URI", "delegated scope", "federated credential", "service principal secret or certificate",
	}
	if !slices.Equal(got.Unexpected, want) || !got.Drifted || !got.SoleOwner {
		t.Errorf("got %+v, want %v, drift and a sole owner", got, want)
	}
	for _, required = range []string{"true", "false"} {
		got, err := c.Get(context.Background(), testID)
		if err != nil || got.GrantRequired != (required == "true") {
			t.Errorf("appRoleAssignmentRequired %s: got %+v, %v", required, got, err)
		}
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
		if !slices.Contains(got.Unexpected, "service principal owner") {
			t.Errorf("%s: the service principal's owners were not reported", name)
		}
	}

	// Someone else can build an app with the right tag, then make the controller its only owner.
	owners = `{"value":[{"id":"` + testID + `"}]}`
	for _, createdBy = range []string{"", otherID} {
		if got, err := c.Get(context.Background(), testID); err != nil || got.Owner != "" {
			t.Errorf("created by %q: got %+v, %v", createdBy, got, err)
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

func TestEnableSignInDoesOnlyWhatIsMissing(t *testing.T) {
	want := App{Credential: PodCredential("https://issuer.test", "spiffe://test.local/ns/guest-a/sa/api")}
	other := PodCredential("https://issuer.test", "spiffe://test.local/ns/attacker/sa/api")
	credentials := "/applications/" + testID + "/federatedIdentityCredentials"
	for name, tc := range map[string]struct {
		principal string
		has       *Credential
		open      bool
		calls     []string
	}{
		"new app":          {"", nil, true, []string{"POST /servicePrincipals", "POST " + credentials}},
		"no credential":    {testID, nil, false, []string{"POST " + credentials}},
		"wrong credential": {testID, other, false, []string{"PATCH " + credentials + "/workload-identity"}},
		"open to all":      {testID, want.Credential, true, []string{"PATCH /servicePrincipals/" + testID}},
		"nothing missing":  {testID, want.Credential, false, nil},
	} {
		var calls []string
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls = append(calls, r.Method+" "+r.URL.Path)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if strings.HasPrefix(r.URL.Path, "/servicePrincipals") && body["appRoleAssignmentRequired"] != true {
				t.Errorf("%s: any app in the tenant could get a token", name)
			}
			if strings.HasPrefix(r.URL.Path, "/servicePrincipals/") {
				return
			}
			if r.URL.Path == "/servicePrincipals" {
				if owner := body["owners@odata.bind"].([]any)[0].(string); !strings.HasSuffix(owner, "/"+testID) {
					t.Errorf("%s: owner = %q", name, owner)
				}
			} else if body["subject"] != want.Credential.Subject || body["audiences"].([]any)[0] != "api://AzureADTokenExchange" {
				t.Errorf("%s: credential = %v", name, body)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"` + testID + `"}`))
		})
		got := &App{ObjectID: testID, ClientID: testID, PrincipalID: tc.principal, Credential: tc.has, GrantRequired: !tc.open}
		if err := c.EnableSignIn(context.Background(), got, want); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !slices.Equal(calls, tc.calls) || got.PrincipalID != testID || !got.GrantRequired {
			t.Errorf("%s: calls = %v, want %v", name, calls, tc.calls)
		}
	}
}

func TestCredentialWithAnyOtherAudienceNeverMatches(t *testing.T) {
	want := App{Credential: PodCredential("https://i", "spiffe://s")}
	for name, audiences := range map[string]string{
		"right": `["api://AzureADTokenExchange"]`,
		"none":  `[]`,
		"wrong": `["x"]`,
		"two":   `["api://AzureADTokenExchange","x"]`,
	} {
		c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"value":[{"name":"workload-identity","issuer":"https://i","subject":"spiffe://s","audiences":` + audiences + `}]}`))
		})
		got := App{ObjectID: testID, PrincipalID: testID, GrantRequired: true}
		if err := c.inspectCredentials(context.Background(), &got); err != nil {
			t.Fatal(err)
		}
		if got.SignInReady(want) != (name == "right") {
			t.Errorf("%s: SignInReady = %v", name, got.SignInReady(want))
		}
	}
}
