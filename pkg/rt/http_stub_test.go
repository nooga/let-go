//go:build lg_no_http

package rt

import "testing"

func TestRequireNSWithoutHTTP(t *testing.T) {
	checkOmittedNamespace(t, "http", "lg_no_http")
}
