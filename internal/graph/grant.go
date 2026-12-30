package graph

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Grant IDs are base64 text, so anything else stays out of a request path.
var grantID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Grant is one service principal's hold on one role of another.
type Grant struct {
	// PrincipalID is the service principal that gets the role.
	PrincipalID string
	// ResourceID is the service principal that offers the role.
	ResourceID string
	RoleID     string
}

type assignment struct {
	ID          string `json:"id,omitempty"`
	PrincipalID string `json:"principalId"`
	ResourceID  string `json:"resourceId"`
	RoleID      string `json:"appRoleId"`
}

func (g Grant) check() error {
	if !IsGUID(g.PrincipalID) || !IsGUID(g.ResourceID) || !IsGUID(g.RoleID) {
		return errors.New("a grant needs three GUIDs")
	}
	return nil
}

// PrincipalBelongs reports whether this service principal is the one the controller made for app.
// Both the owner tag and the URI must match, because two objects can work out the same URI.
// The controller must have created it and be its only owner, because any tenant member can copy a tag.
// It is false when Entra does not show the principal.
func (c *Client) PrincipalBelongs(ctx context.Context, principalID string, app App) (bool, error) {
	if !IsGUID(principalID) {
		return false, fmt.Errorf("principal ID %q is not a GUID", principalID)
	}
	var got principal
	err := c.do(ctx, http.MethodGet, "/servicePrincipals/"+principalID+"?$select=servicePrincipalNames,tags,createdByAppId", nil, &got)
	if isNotFound(err) {
		return false, nil
	}
	// Entra adds the app's own tags to its service principal's, so the same tag can show twice.
	slices.Sort(got.Tags)
	owner := c.ownerOf(got.CreatedBy, slices.Compact(got.Tags))
	if err != nil || owner == "" || owner != app.Owner || !slices.Contains(got.Names, app.IdentifierURI) {
		return false, err
	}
	return c.solelyOwned(ctx, "/servicePrincipals/"+principalID)
}

// FindGrant returns the grant's ID, or nothing when Entra shows no such grant.
func (c *Client) FindGrant(ctx context.Context, g Grant) (string, error) {
	if err := g.check(); err != nil {
		return "", err
	}
	// Only this resource's roles are read, so a caller can't hide one behind many roles on other apps.
	path := "/servicePrincipals/" + g.PrincipalID + "/appRoleAssignments?$filter=" + url.QueryEscape("resourceId eq "+g.ResourceID)
	// Every page is read. Saying "none" with pages unread could leave a grant behind.
	for {
		var got struct {
			Value []assignment `json:"value"`
			Next  string       `json:"@odata.nextLink"`
		}
		if err := c.do(ctx, http.MethodGet, path, nil, &got); err != nil {
			return "", err
		}
		for _, a := range got.Value {
			if strings.EqualFold(a.ResourceID, g.ResourceID) && strings.EqualFold(a.RoleID, g.RoleID) &&
				strings.EqualFold(a.PrincipalID, g.PrincipalID) {
				return a.ID, nil
			}
		}
		if got.Next == "" {
			return "", nil
		}
		// The token goes wherever the link points. The slash ends the host name, so no longer one can match.
		next, ok := strings.CutPrefix(got.Next, c.base()+"/")
		if !ok {
			return "", errors.New("graph returned a next page outside Graph")
		}
		path = "/" + next
	}
}

// AddGrant gives the role. Entra refuses a second copy of the same grant.
func (c *Client) AddGrant(ctx context.Context, g Grant) error {
	if err := g.check(); err != nil {
		return err
	}
	body := assignment{PrincipalID: g.PrincipalID, ResourceID: g.ResourceID, RoleID: g.RoleID}
	return c.do(ctx, http.MethodPost, "/servicePrincipals/"+g.ResourceID+"/appRoleAssignedTo", body, nil)
}

// RemoveGrant takes the role away. id must come from FindGrant, never from status.
func (c *Client) RemoveGrant(ctx context.Context, g Grant, id string) error {
	if err := g.check(); err != nil {
		return err
	}
	if !grantID.MatchString(id) {
		return errors.New("graph returned a grant with no usable ID")
	}
	return c.do(ctx, http.MethodDelete, "/servicePrincipals/"+g.ResourceID+"/appRoleAssignedTo/"+id, nil, nil)
}
