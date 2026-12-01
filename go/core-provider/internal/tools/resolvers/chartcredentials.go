package resolvers

import (
	"context"
	"errors"
	"fmt"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/pkg/chartrepo"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	"github.com/krateo-platformops/plumbing/helm/getter"
	"k8s.io/client-go/dynamic"
)

// CredentialedChartURL is the URL to hand the getter together with credOpts. For a credentialed Helm
// repository pull it is the chart's own URL, resolved from the repository's index and checked to be on
// the repository's scheme and host (pkg/chartrepo): the getter would otherwise send the credential to
// whatever host the index names. Anything else (no credential, oci, a direct tgz) is nfo.Url as is.
// Handing the getter the checked URL means it fetches exactly what was checked.
func CredentialedChartURL(ctx context.Context, nfo *v1alpha1.ChartInfo, credOpts []getter.Option) (string, error) {
	if len(credOpts) == 0 {
		return nfo.Url, nil
	}
	var g getter.GetOptions
	for _, o := range credOpts {
		if err := o(&g); err != nil {
			return "", err
		}
	}
	resolved, err := chartrepo.Resolve(ctx, nfo.Url, nfo.Repo, nfo.Version, nfo.InsecureSkipVerifyTLS, g.Username, g.Password)
	if err != nil {
		return "", err
	}
	if resolved == "" {
		return nfo.Url, nil
	}
	return resolved, nil
}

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
