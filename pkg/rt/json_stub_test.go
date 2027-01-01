//go:build lg_no_json

package rt

import "testing"

func TestRequireNSWithoutJSON(t *testing.T) {
	checkOmittedNamespace(t, "json", "lg_no_json")
	checkOmittedNamespace(t, "transit", "lg_no_json")
}
