package controller

import (
	"fmt"
	"slices"
	"strings"

	entrav1alpha1 "github.com/cujarrett/entra-controller/api/v1alpha1"
	"github.com/cujarrett/entra-controller/internal/graph"
)

// namePart is where a shared role's pattern takes the EntraAppRole's name.
const namePart = "{name}"

// reservedNames can never go into a shared role's pattern.
// Temporal treats a role on temporal-system as that role on every namespace.
var reservedNames = []string{"temporal-system"}

// SharedRole is a kind of role that every team may add to one app that no EntraApp stands for.
// The operator sets the pattern, and the name inside it is always the team's own namespace.
type SharedRole struct {
	ApplicationID string
	PrincipalID   string
	Pattern       string
}

// ParseSharedRole reads "<kind>=<application object ID>,<service principal object ID>,<pattern>".
func ParseSharedRole(s string) (string, SharedRole, error) {
	kind, rest, _ := strings.Cut(s, "=")
	parts := strings.Split(rest, ",")
	if kind == "" || len(parts) != 3 || !graph.IsGUID(parts[0]) || !graph.IsGUID(parts[1]) {
		return "", SharedRole{}, fmt.Errorf("want <kind>=<application ID>,<service principal ID>,<pattern>")
	}
	if strings.Count(parts[2], namePart) != 1 {
		return "", SharedRole{}, fmt.Errorf("the pattern needs %s exactly once", namePart)
	}
	return kind, SharedRole{ApplicationID: parts[0], PrincipalID: parts[1], Pattern: parts[2]}, nil
}

func (s SharedRole) value(name string) string { return strings.Replace(s.Pattern, namePart, name, 1) }

// checkName reports whether a role may use its name. When it may not, reason and msg say why.
// A shared role must be named after its own namespace, so no team can take another's name.
func checkName(role *entrav1alpha1.EntraAppRole) (reason, msg string, ok bool) {
	name := role.Spec.Name
	// A role on the team's own app can't affect another team, so any name is fine.
	if role.Spec.SharedRole == "" {
		return "", "", true
	}
	if slices.ContainsFunc(reservedNames, func(r string) bool { return strings.EqualFold(r, name) }) {
		return "ReservedName", fmt.Sprintf("The name %q is reserved, so no shared role may use it", name), false
	}
	if name != role.Namespace {
		return "NameNotOwned", fmt.Sprintf("A shared role here must be named %q, after its namespace", role.Namespace), false
	}
	return "", "", true
}
