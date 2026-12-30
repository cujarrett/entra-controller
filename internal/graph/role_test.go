package graph

import (
	"context"
	"io"
	"net/http"
	"testing"
)

func TestSetRolesSendsTheWholeList(t *testing.T) {
	for name, tc := range map[string]struct {
		roles []Role
		want  string
	}{
		"empty": {nil, `{"appRoles":[]}`},
		"one": {[]Role{NewRole(testID, "Data.Read")}, `{"appRoles":[{"id":"` + testID + `","value":"Data.Read",` +
			`"displayName":"Data.Read","description":"Data.Read","allowedMemberTypes":["Application"],"isEnabled":true}]}`},
	} {
		var got, call string
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			got, call = string(body), r.Method+" "+r.URL.Path
			w.WriteHeader(http.StatusNoContent)
		})
		if err := c.SetRoles(context.Background(), testID, tc.roles); err != nil {
			t.Fatal(err)
		}
		if got != tc.want || call != "PATCH /applications/"+testID {
			t.Errorf("%s: %s %s", name, call, got)
		}
	}
}
