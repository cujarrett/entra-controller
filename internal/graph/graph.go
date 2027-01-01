// Package graph wraps the few Microsoft Graph calls the controller makes.
package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultBaseURL = "https://graph.microsoft.com/v1.0"

	// ownerTagPrefix starts the tag that records which EntraApp owns an app registration.
	ownerTagPrefix = "entra-controller-owner:"

	// singleTenant lets only this tenant's identities use the app.
	singleTenant = "AzureADMyOrg"

	// tokenVersion 2 makes Entra issue tokens from login.microsoftonline.com/<tenant>/v2.0,
	// which is the issuer every app here checks.
	tokenVersion = 2

	// credentialName is the one federated credential the controller adds to each app.
	credentialName = "workload-identity"

	maxBody = 1 << 20

	appFields = "id,appId,displayName,identifierUris,signInAudience,tags,api,passwordCredentials,keyCredentials," +
		"web,spa,publicClient,isFallbackPublicClient,requiredResourceAccess,appRoles,createdByAppId"
)

// httpClient never follows a redirect, so a token only ever goes to the host it was meant for.
var httpClient = &http.Client{
	Transport:     newTransport(),
	Timeout:       30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// newTransport checks a quiet connection with a ping and closes it when no answer comes.
// An outage can leave a dead connection open, and every call would wait on it and time out.
func newTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.HTTP2 = &http.HTTP2Config{SendPingTimeout: 10 * time.Second}
	return t
}

var guid = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// IsGUID reports whether s has the shape of an Entra ID.
func IsGUID(s string) bool { return guid.MatchString(s) }

// App is the part of an app registration the controller manages.
type App struct {
	ObjectID      string
	ClientID      string
	DisplayName   string
	IdentifierURI string
	// Owner is "<cluster>/<kubernetes namespace>/<name>" of the EntraApp that created it.
	// It is empty for an app made any other way, even one that copies the tag.
	Owner string
	// Drifted means a setting that decides who can get a token differs from what Create sets.
	Drifted bool
	// SoleOwner means the controller is the app's one and only owner in Entra.
	// Anyone else who owns the app can change it.
	SoleOwner bool
	// Unexpected names each kind of access that this controller never adds, such as "client secret".
	Unexpected []string
	// Roles is every role the app offers. EntraAppRole objects decide which ones belong.
	Roles []Role

	// PrincipalID is the object ID of the app's service principal, the identity that signs in.
	// It is empty when the app has none yet.
	PrincipalID string
	// GrantRequired means only a caller that holds one of the app's roles can get a token for it.
	// Entra's default lets every app in the tenant get one.
	GrantRequired bool
	// Credential is the pod identity the app trusts. It is nil when the app trusts none yet.
	Credential *Credential
}

// Credential names the one pod identity that may sign in as the app.
type Credential struct {
	Issuer   string
	Subject  string
	Audience string
}

// PodCredential trusts the SPIFFE identity subject, as issued by issuer.
func PodCredential(issuer, subject string) *Credential {
	return &Credential{Issuer: issuer, Subject: subject, Audience: entraAssertionAudience}
}

// Error is a refused Graph call. It holds the status and Graph's short code, never the body.
type Error struct {
	Status     int
	Code       string
	RetryAfter time.Duration
}

func (e *Error) Error() string { return fmt.Sprintf("graph returned %d %s", e.Status, e.Code) }

// Denied reports whether Graph turned the call away before doing any work.
// Status 400 counts. Entra gives it for a few seconds when a deleted app's URI is used again.
func (e *Error) Denied() bool {
	switch e.Status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		return true
	}
	return false
}

// MaybeTooSoon reports whether Graph gives this answer about an app it has not finished creating.
// Its servers catch up at different times, so one can say 403, 404 or "already exists" for a while.
func (e *Error) MaybeTooSoon() bool {
	return e.Status == http.StatusForbidden || e.Status == http.StatusNotFound || e.Status == http.StatusConflict
}

// Client talks to Microsoft Graph.
type Client struct {
	// Token returns a bearer token for Graph.
	Token func(ctx context.Context) (string, error)
	// PrincipalID is the controller's own service principal. It becomes an owner of each app,
	// because Application.ReadWrite.OwnedBy allows changes only to apps the caller owns.
	PrincipalID string
	// ClientID is the controller's own client ID. Entra records it on each app the controller creates.
	ClientID string
	// BaseURL defaults to Graph v1.0.
	BaseURL string
}

type application struct {
	ID             string   `json:"id,omitempty"`
	AppID          string   `json:"appId,omitempty"`
	DisplayName    string   `json:"displayName,omitempty"`
	IdentifierURIs []string `json:"identifierUris,omitempty"`
	SignInAudience string   `json:"signInAudience,omitempty"`
	Tags           []string `json:"tags,omitempty"`
	API            *api     `json:"api,omitempty"`
	Owners         []string `json:"owners@odata.bind,omitempty"`

	// The controller only reads the fields below.
	CreatedBy              string            `json:"createdByAppId,omitempty"`
	PasswordCredentials    []json.RawMessage `json:"passwordCredentials,omitempty"`
	KeyCredentials         []json.RawMessage `json:"keyCredentials,omitempty"`
	Web                    *redirects        `json:"web,omitempty"`
	SPA                    *redirects        `json:"spa,omitempty"`
	PublicClient           *redirects        `json:"publicClient,omitempty"`
	IsFallbackPublicClient bool              `json:"isFallbackPublicClient,omitempty"`
	RequiredResourceAccess []json.RawMessage `json:"requiredResourceAccess,omitempty"`
	AppRoles               []Role            `json:"appRoles,omitempty"`
}

type api struct {
	RequestedAccessTokenVersion int               `json:"requestedAccessTokenVersion"`
	OAuth2PermissionScopes      []json.RawMessage `json:"oauth2PermissionScopes,omitempty"`
	PreAuthorizedApplications   []json.RawMessage `json:"preAuthorizedApplications,omitempty"`
}

type redirects struct {
	RedirectURIs []string `json:"redirectUris,omitempty"`
}

type principal struct {
	ID     string   `json:"id,omitempty"`
	AppID  string   `json:"appId,omitempty"`
	Tags   []string `json:"tags,omitempty"`
	Owners []string `json:"owners@odata.bind,omitempty"`
	// GrantRequired is left out when false, so no call can turn it off.
	GrantRequired bool `json:"appRoleAssignmentRequired,omitempty"`

	// The controller only reads the fields below.
	CreatedBy           string            `json:"createdByAppId,omitempty"`
	Names               []string          `json:"servicePrincipalNames,omitempty"`
	PasswordCredentials []json.RawMessage `json:"passwordCredentials,omitempty"`
	KeyCredentials      []json.RawMessage `json:"keyCredentials,omitempty"`
}

type federatedCredential struct {
	Name      string   `json:"name,omitempty"`
	Issuer    string   `json:"issuer"`
	Subject   string   `json:"subject"`
	Audiences []string `json:"audiences"`
}

// page is one page of a Graph list.
type page struct {
	Value []struct {
		ID string `json:"id"`
	} `json:"value"`
	Next string `json:"@odata.nextLink"`
}

// Get returns the app with this object ID, or nil when Entra does not show it.
func (c *Client) Get(ctx context.Context, objectID string) (*App, error) {
	if !IsGUID(objectID) {
		return nil, fmt.Errorf("object ID %q is not a GUID", objectID)
	}
	var got application
	err := c.do(ctx, http.MethodGet, "/applications/"+objectID+"?$select="+appFields, nil, &got)
	if isNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return c.inspect(ctx, got)
}

// Find returns the app holding this identifier URI, or nil. Entra lets one app per tenant hold a URI.
func (c *Client) Find(ctx context.Context, identifierURI string) (*App, error) {
	filter := "identifierUris/any(u:u eq '" + strings.ReplaceAll(identifierURI, "'", "''") + "')"
	var got struct {
		Value []application `json:"value"`
	}
	path := "/applications?$select=" + appFields + "&$filter=" + url.QueryEscape(filter)
	if err := c.do(ctx, http.MethodGet, path, nil, &got); err != nil {
		return nil, err
	}
	switch len(got.Value) {
	case 0:
		return nil, nil
	case 1:
		return c.inspect(ctx, got.Value[0])
	default:
		return nil, errors.New("more than one app holds the same identifier URI")
	}
}

// Create makes the app. The URI is part of the same call, so Entra refuses a second copy
// if the first answer was lost.
func (c *Client) Create(ctx context.Context, want App) (*App, error) {
	body := settings(want)
	body.Tags = []string{ownerTagPrefix + want.Owner}
	body.Owners = c.selfAsOwner()
	var got application
	if err := c.do(ctx, http.MethodPost, "/applications", body, &got); err != nil {
		return nil, err
	}
	if !IsGUID(got.ID) || !IsGUID(got.AppID) {
		return nil, errors.New("graph created an app but returned no usable IDs")
	}
	app := c.toApp(got)
	app.Owner, app.SoleOwner = want.Owner, true
	return app, nil
}

// EnableSignIn gives the app a service principal and makes it trust want's pod identity.
// It does only the steps that got shows are missing or different.
func (c *Client) EnableSignIn(ctx context.Context, got *App, want App) error {
	if !IsGUID(got.ObjectID) || !IsGUID(got.ClientID) {
		return errors.New("the app has no usable IDs")
	}
	if want.Credential == nil || want.Credential.Issuer == "" || want.Credential.Subject == "" {
		return errors.New("no pod identity to trust")
	}
	if got.PrincipalID == "" {
		var made principal
		body := principal{
			AppID: got.ClientID, Tags: []string{ownerTagPrefix + want.Owner}, Owners: c.selfAsOwner(), GrantRequired: true,
		}
		if err := c.do(ctx, http.MethodPost, "/servicePrincipals", body, &made); err != nil {
			return err
		}
		if !IsGUID(made.ID) {
			return errors.New("graph created a service principal but returned no usable ID")
		}
		got.PrincipalID, got.GrantRequired = made.ID, true
	}
	if !got.GrantRequired {
		if !IsGUID(got.PrincipalID) {
			return fmt.Errorf("principal ID %q is not a GUID", got.PrincipalID)
		}
		if err := c.do(ctx, http.MethodPatch, "/servicePrincipals/"+got.PrincipalID, principal{GrantRequired: true}, nil); err != nil {
			return err
		}
		got.GrantRequired = true
	}

	path := "/applications/" + got.ObjectID + "/federatedIdentityCredentials"
	body := federatedCredential{
		Issuer: want.Credential.Issuer, Subject: want.Credential.Subject, Audiences: []string{want.Credential.Audience},
	}
	switch {
	case got.Credential == nil:
		body.Name = credentialName
		return c.do(ctx, http.MethodPost, path, body, nil)
	case *got.Credential != *want.Credential:
		return c.do(ctx, http.MethodPatch, path+"/"+credentialName, body, nil)
	}
	return nil
}

// selfAsOwner names the controller as owner, since OwnedBy only allows changes to what it owns.
func (c *Client) selfAsOwner() []string {
	return []string{c.base() + "/directoryObjects/" + c.PrincipalID}
}

func (c *Client) base() string {
	if c.BaseURL == "" {
		return defaultBaseURL
	}
	return c.BaseURL
}

// inspect adds what Entra keeps outside the app itself: owners, service principal and federated credentials.
// An app without an owner tag is never touched, so it needs no closer look.
func (c *Client) inspect(ctx context.Context, a application) (*App, error) {
	app := c.toApp(a)
	if app.Owner == "" {
		return app, nil
	}
	if !IsGUID(a.ID) || !IsGUID(a.AppID) {
		return nil, errors.New("graph returned an app with no usable IDs")
	}
	var err error
	if app.SoleOwner, err = c.solelyOwned(ctx, "/applications/"+a.ID); err != nil {
		return nil, err
	}
	if err := c.inspectCredentials(ctx, app); err != nil {
		return nil, err
	}
	return app, c.inspectPrincipal(ctx, app)
}

func (c *Client) solelyOwned(ctx context.Context, path string) (bool, error) {
	var owners page
	if err := c.do(ctx, http.MethodGet, path+"/owners?$select=id", nil, &owners); err != nil {
		return false, err
	}
	return owners.Next == "" && len(owners.Value) == 1 && strings.EqualFold(owners.Value[0].ID, c.PrincipalID), nil
}

// inspectCredentials reads the controller's own credential. Any other one lets someone else sign in as the app.
func (c *Client) inspectCredentials(ctx context.Context, app *App) error {
	var got struct {
		Value []federatedCredential `json:"value"`
		Next  string                `json:"@odata.nextLink"`
	}
	if err := c.do(ctx, http.MethodGet, "/applications/"+app.ObjectID+"/federatedIdentityCredentials", nil, &got); err != nil {
		return err
	}
	extra := got.Next != ""
	for _, f := range got.Value {
		if f.Name != credentialName {
			extra = true
			continue
		}
		app.Credential = &Credential{Issuer: f.Issuer, Subject: f.Subject}
		// Any other count leaves Audience empty, so it never matches and gets repaired.
		if len(f.Audiences) == 1 {
			app.Credential.Audience = f.Audiences[0]
		}
	}
	if extra {
		app.Unexpected = append(app.Unexpected, "federated credential")
	}
	return nil
}

// inspectPrincipal reads the service principal. It has secrets and owners of its own,
// so access can be added there without the app showing it.
func (c *Client) inspectPrincipal(ctx context.Context, app *App) error {
	var got principal
	path := "/servicePrincipals(appId='" + app.ClientID + "')?$select=id,appId,appRoleAssignmentRequired,passwordCredentials,keyCredentials"
	err := c.do(ctx, http.MethodGet, path, nil, &got)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !IsGUID(got.ID) {
		return errors.New("graph returned a service principal with no usable ID")
	}
	app.PrincipalID, app.GrantRequired = got.ID, got.GrantRequired
	if len(got.PasswordCredentials) > 0 || len(got.KeyCredentials) > 0 {
		app.Unexpected = append(app.Unexpected, "service principal secret or certificate")
	}
	sole, err := c.solelyOwned(ctx, "/servicePrincipals/"+got.ID)
	if err != nil {
		return err
	}
	if !sole {
		app.Unexpected = append(app.Unexpected, "service principal owner")
	}
	return nil
}

// Update puts the managed settings back. It never touches tags, so it cannot change the owner.
func (c *Client) Update(ctx context.Context, objectID string, want App) error {
	if !IsGUID(objectID) {
		return fmt.Errorf("object ID %q is not a GUID", objectID)
	}
	return c.do(ctx, http.MethodPatch, "/applications/"+objectID, settings(want), nil)
}

// Delete moves the service principal, then the app, to Entra's deleted items for 30 days.
// It clears got.PrincipalID once that part is done, so a retry knows.
// The service principal goes by ID, because Entra can leave a new one behind when only its app is deleted.
// Not found stays an error, because Entra can say it for an app created seconds ago.
// The caller looks again, rather than leaving a live app behind.
func (c *Client) Delete(ctx context.Context, got *App) error {
	if !IsGUID(got.ObjectID) {
		return fmt.Errorf("object ID %q is not a GUID", got.ObjectID)
	}
	if got.PrincipalID != "" {
		if !IsGUID(got.PrincipalID) {
			return fmt.Errorf("principal ID %q is not a GUID", got.PrincipalID)
		}
		if err := c.do(ctx, http.MethodDelete, "/servicePrincipals/"+got.PrincipalID, nil, nil); err != nil {
			return err
		}
		got.PrincipalID = ""
	}
	return c.do(ctx, http.MethodDelete, "/applications/"+got.ObjectID, nil, nil)
}

// Matches reports whether the app has every setting want asks for.
func (a App) Matches(want App) bool {
	return !a.Drifted && a.DisplayName == want.DisplayName && a.IdentifierURI == want.IdentifierURI
}

// SignInReady reports whether the app trusts exactly want's pod identity,
// and has a service principal that only granted callers can get a token for.
func (a App) SignInReady(want App) bool {
	return a.PrincipalID != "" && a.GrantRequired && a.Credential != nil && want.Credential != nil && *a.Credential == *want.Credential
}

func settings(want App) application {
	return application{
		DisplayName:    want.DisplayName,
		IdentifierURIs: []string{want.IdentifierURI},
		SignInAudience: singleTenant,
		API:            &api{RequestedAccessTokenVersion: tokenVersion},
	}
}

func (c *Client) toApp(a application) *App {
	out := &App{
		ObjectID:    a.ID,
		ClientID:    a.AppID,
		DisplayName: a.DisplayName,
		Owner:       c.ownerOf(a.CreatedBy, a.Tags),
		Unexpected:  unexpected(a),
		Roles:       a.AppRoles,
		Drifted: a.SignInAudience != singleTenant || len(a.IdentifierURIs) != 1 ||
			a.API == nil || a.API.RequestedAccessTokenVersion != tokenVersion,
	}
	if len(a.IdentifierURIs) == 1 {
		out.IdentifierURI = a.IdentifierURIs[0]
	}
	return out
}

// unexpected lists access that someone else must have added.
func unexpected(a application) []string {
	hasRedirect := func(r *redirects) bool { return r != nil && len(r.RedirectURIs) > 0 }
	var found []string
	for _, check := range []struct {
		name string
		bad  bool
	}{
		{"client secret", len(a.PasswordCredentials) > 0},
		{"certificate", len(a.KeyCredentials) > 0},
		{"redirect URI", hasRedirect(a.Web) || hasRedirect(a.SPA) || hasRedirect(a.PublicClient)},
		{"public client sign-in", a.IsFallbackPublicClient},
		{"delegated scope", a.API != nil && len(a.API.OAuth2PermissionScopes) > 0},
		{"pre-authorized app", a.API != nil && len(a.API.PreAuthorizedApplications) > 0},
		{"API permission", len(a.RequiredResourceAccess) > 0},
	} {
		if check.bad {
			found = append(found, check.name)
		}
	}
	return found
}

// ownerOf reads the owner tag of something the controller created. Two owner tags count as none.
// Any tenant member can copy a tag, then hand over the app with access already on it.
// Only Entra can write who created it.
func (c *Client) ownerOf(createdBy string, tags []string) string {
	if c.ClientID == "" || !strings.EqualFold(createdBy, c.ClientID) {
		return ""
	}
	owners := slices.DeleteFunc(slices.Clone(tags), func(t string) bool { return !strings.HasPrefix(t, ownerTagPrefix) })
	if len(owners) != 1 {
		return ""
	}
	return strings.TrimPrefix(owners[0], ownerTagPrefix)
}

func isNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	token, err := c.Token(ctx)
	if err != nil {
		return err
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base()+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("graph request: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	limited := io.LimitReader(resp.Body, maxBody)

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var refused struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.NewDecoder(limited).Decode(&refused)
		seconds, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		return &Error{
			Status:     resp.StatusCode,
			Code:       refused.Error.Code,
			RetryAfter: time.Duration(seconds) * time.Second,
		}
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(limited).Decode(out); err != nil {
		return errors.New("graph response is not valid JSON")
	}
	return nil
}
