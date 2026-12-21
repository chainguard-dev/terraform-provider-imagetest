// Package childiam selects the bounded runtime roles provisioned by the account.
package childiam

import (
	"fmt"
	"os"
	"regexp"
)

const Path = "/credproducer-child/"

// Account returns an IAM ARN prefix. An unset variable preserves other accounts'
// existing behavior. Never silently fall back on a malformed opt-in.
func Account() (string, error) {
	id, set := os.LookupEnv("IMAGETEST_CHILD_ROLE_ACCOUNT")
	if !set {
		return "", nil
	}
	if !regexp.MustCompile("^[0-9]{12}$").MatchString(id) {
		return "", fmt.Errorf("IMAGETEST_CHILD_ROLE_ACCOUNT must be a 12-digit account ID")
	}
	return "arn:aws:iam::" + id + ":", nil
}
