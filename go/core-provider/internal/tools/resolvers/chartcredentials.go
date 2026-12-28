package resolvers

import (
	"context"
	"errors"
	"fmt"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	"github.com/krateo-platformops/plumbing/helm/getter"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
		secret, err := pullsecret.Password(ctx, dyn, pullsecret.PasswordUse{
			Ref: pullsecret.Ref{Name: c.PasswordRef.Name, Namespace: c.PasswordRef.Namespace}, Key: c.PasswordRef.Key,
			DefinitionNamespace: cdNamespace, ChartURL: nfo.Url, InsecureSkipVerifyTLS: nfo.InsecureSkipVerifyTLS,
		}, func() (string, error) { return GetSecret(ctx, dyn, *c.PasswordRef) })
		if err != nil {
			return nil, fmt.Errorf("failed to get secret: %w", err)
		}
		return []getter.Option{getter.WithCredentials(c.Username, secret)}, nil
	}
	return nil, errors.New("spec.chart.credentials sets neither pullSecretRef nor username with passwordRef")
}

// ChartReferenceRefusal says why rule refuses the Secret reference of nfo, whatever the rule's mode is: nil when it
// does not. An error means the Secret has to answer and could not be read, so it is not known; NamespaceRule reads
// nothing.
func ChartReferenceRefusal(ctx context.Context, dyn dynamic.Interface, rule *pullsecret.Rule, nfo *v1alpha1.ChartInfo, cdNamespace string) (*pullsecret.Refusal, error) {
	if nfo == nil || nfo.Credentials == nil {
		return nil, nil
	}
	if r := nfo.Credentials.PullSecretRef; r != nil {
		if rule == pullsecret.NamespaceRule {
			return pullsecret.PullSecretNamespace(r.Namespace, cdNamespace), nil
		}
		return nil, nil
	}
	r := nfo.Credentials.PasswordRef
	if r == nil {
		return nil, nil
	}
	if rule == pullsecret.NamespaceRule {
		return pullsecret.PasswordNamespace(r.Namespace, cdNamespace), nil
	}
	if refusal := pullsecret.PasswordAddress(nfo.Url, nfo.InsecureSkipVerifyTLS); refusal != nil {
		return refusal, nil
	}
	sec, err := dyn.Resource(secretGVR).Namespace(r.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return pullsecret.PasswordRegistry(sec.GetAnnotations(), nfo.Url), nil
}

// EnforcedChartReferenceRefusal is the refusal of the first rule that is on and refuses the reference, nil when none
// does. After NamespaceRule refused, the Secret is not read for the other one.
func EnforcedChartReferenceRefusal(ctx context.Context, dyn dynamic.Interface, nfo *v1alpha1.ChartInfo, cdNamespace string) (*pullsecret.Refusal, error) {
	for _, rule := range pullsecret.Rules() {
		if !rule.On() {
			continue
		}
		if refusal, err := ChartReferenceRefusal(ctx, dyn, rule, nfo, cdNamespace); refusal != nil || err != nil {
			return refusal, err
		}
	}
	return nil, nil
}

var secretGVR = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
