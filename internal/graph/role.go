package graph

import (
	"context"
	"fmt"
	"net/http"
	"slices"
)

// Role is one role that an app offers.
type Role struct {
	ID          string   `json:"id"`
	Value       string   `json:"value"`
	DisplayName string   `json:"displayName"`
	Description string   `json:"description"`
	Members     []string `json:"allowedMemberTypes"`
	Enabled     bool     `json:"isEnabled"`
}

// NewRole builds a role that only apps can hold, never people.
func NewRole(id, value string) Role {
	return Role{ID: id, Value: value, DisplayName: value, Description: value, Members: []string{"Application"}, Enabled: true}
}

// Offers reports whether have gives the same access as want. Its display text doesn't count.
func (have Role) Offers(want Role) bool {
	return have.ID == want.ID && have.Value == want.Value && have.Enabled == want.Enabled && slices.Equal(have.Members, want.Members)
}

// SetRoles replaces the app's whole list of roles, because Entra has no call for a single one.
// Entra refuses to drop a role that is still enabled, so a list built from an old read can't take one away.
func (c *Client) SetRoles(ctx context.Context, objectID string, roles []Role) error {
	if !IsGUID(objectID) {
		return fmt.Errorf("object ID %q is not a GUID", objectID)
	}
	body := struct {
		AppRoles []Role `json:"appRoles"`
	}{AppRoles: append([]Role{}, roles...)}
	return c.do(ctx, http.MethodPatch, "/applications/"+objectID, body, nil)
}
