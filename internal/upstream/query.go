package upstream

import (
	"net/url"
	"strings"

	"github.com/ningw42/copilotd/internal/apierror"
	"github.com/ningw42/copilotd/internal/endpoint"
)

// CheckQuery applies the outbound Route's query policy, independent of the
// inbound Surface. No caller of /interactions may send API keys in URLs.
// Inspect only names; accepted queries travel verbatim.
func CheckQuery(route endpoint.Route, rawQuery string) *apierror.Error {
	if route != endpoint.RouteGoogleInteractions || rawQuery == "" || rawQuery == "alt=sse" {
		return nil
	}
	for param := range strings.FieldsFuncSeq(rawQuery, func(r rune) bool { return r == '&' || r == ';' }) {
		name, _, _ := strings.Cut(param, "=")
		decoded, err := url.QueryUnescape(name)
		if err != nil || strings.EqualFold(decoded, "key") {
			return apierror.Reject(apierror.InvalidRequest, "invalid query parameters for /interactions")
		}
	}
	return nil
}
