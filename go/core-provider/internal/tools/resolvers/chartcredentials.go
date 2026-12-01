package resolvers

import (
	"context"
	"errors"
	"fmt"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	"github.com/krateo-platformops/plumbing/helm/getter"
	"k8s.io/client-go/dynamic"
)

// ChartCredentialOptions is the getter option carrying the chart registry credential a ChartInfo
// names: username + passwordRef, or pullSecretRef (a dockerconfigjson Secret). It returns nil options
// when the chart names no credential. cdNamespace is the CompositionDefinition's own namespace, which
// a pullSecretRef in another namespace must have been opened to.
//
// Neither form's value is ever put in an error: the pull-secret errors carry the registry host, the
// Secret's name and the auths keys only (pkg/pullsecret).
func ChartCredentialOptions(ctx context.Context, dyn dynamic.Interface, nfo *v1alpha1.ChartInfo, cdNamespace string) ([]getter.Option, error) {
	if nfo == nil || nfo.Credentials == nil {
		return nil, nil
	}
	c := nfo.Credentials
	switch {
	case c.PullSecretRef != nil && (c.PasswordRef != nil || c.Username != ""):
		// CEL refuses this at admission; a object that predates it is refused here too, never resolved
		// with one form winning.
		return nil, errors.New("spec.chart.credentials sets pullSecretRef together with username/passwordRef: set one form")
	case c.PullSecretRef != nil:
		cred, err := pullsecret.Resolve(ctx, dyn,
			pullsecret.Ref{Name: c.PullSecretRef.Name, Namespace: c.PullSecretRef.Namespace},
			cdNamespace, nfo.Url, nfo.InsecureSkipVerifyTLS)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve the chart pull secret: %w", err)
		}
		return []getter.Option{getter.WithCredentials(cred.Username, cred.Password)}, nil
	case c.PasswordRef != nil:
		secret, err := GetSecret(ctx, dyn, *c.PasswordRef)
		if err != nil {
			return nil, fmt.Errorf("failed to get secret: %w", err)
		}
		return []getter.Option{getter.WithCredentials(c.Username, secret)}, nil
	}
	return nil, errors.New("spec.chart.credentials sets neither pullSecretRef nor username with passwordRef")
}
