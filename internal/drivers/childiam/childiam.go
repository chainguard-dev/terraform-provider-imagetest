// Package childiam selects the bounded runtime roles provisioned by the account.
package childiam

import (
	"errors"
	"fmt"
	"os"
	"regexp"
)

// The variables that opt in to pre-provisioned roles. The ARNs are exact
// deployed values: role names carry a generated suffix, so they cannot be
// derived from the account.
const (
	AccountEnv      = "IMAGETEST_CHILD_ROLE_ACCOUNT"
	ClusterRoleEnv  = "IMAGETEST_EKS_CLUSTER_ROLE_ARN"
	NodeRoleEnv     = "IMAGETEST_EKS_NODE_ROLE_ARN"
	NodeProfileEnv  = "IMAGETEST_EKS_NODE_INSTANCE_PROFILE_ARN"
	namePattern     = `[\w+=,.@-]+$`
	rolePathPattern = `role/credproducer-child/`
	// IAM allows any printable ASCII character except a space in a path.
	profilePathPattern = `instance-profile/([!-~]+/)?`
)

var accountRE = regexp.MustCompile("^[0-9]{12}$")

// EKSRoles are the roles and instance profile one bounded cluster uses.
type EKSRoles struct {
	ClusterRoleARN string
	NodeRoleARN    string
	NodeProfileARN string
}

// Account returns the account whose pre-provisioned roles are in use, or ""
// when the mode is off. It never falls back on a malformed opt-in.
func Account() (string, error) {
	id, set := os.LookupEnv(AccountEnv)
	if !set {
		return "", nil
	}
	if !accountRE.MatchString(id) {
		return "", fmt.Errorf("%s must be a 12-digit account ID", AccountEnv)
	}
	return id, nil
}

// EKS returns the roles to use for a cluster, or nil when the mode is off.
func EKS() (*EKSRoles, error) {
	account, err := Account()
	if err != nil {
		return nil, err
	}
	roles := &EKSRoles{}
	var errs []error
	for _, v := range []struct {
		env, path string
		dst       *string
	}{
		{ClusterRoleEnv, rolePathPattern, &roles.ClusterRoleARN},
		{NodeRoleEnv, rolePathPattern, &roles.NodeRoleARN},
		{NodeProfileEnv, profilePathPattern, &roles.NodeProfileARN},
	} {
		value, set := os.LookupEnv(v.env)
		if account == "" {
			if set {
				errs = append(errs, fmt.Errorf("%s requires %s", v.env, AccountEnv))
			}
			continue
		}
		if !regexp.MustCompile("^arn:aws:iam::" + account + ":" + v.path + namePattern).MatchString(value) {
			errs = append(errs, fmt.Errorf("%s must be the exact ARN deployed in account %s", v.env, account))
			continue
		}
		*v.dst = value
	}
	if account != "" && len(errs) == 0 && roles.ClusterRoleARN == roles.NodeRoleARN {
		errs = append(errs, fmt.Errorf("%s and %s must differ", ClusterRoleEnv, NodeRoleEnv))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	if account == "" {
		return nil, nil
	}
	return roles, nil
}
