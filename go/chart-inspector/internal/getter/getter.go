package getter

import (
	"context"
	"fmt"

	coreprovv1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	CompositionDefinitionGroup    = "core.krateo.io"
	CompositionDefinitionVersion  = "v1alpha1"
	CompositionDefinitionResource = "compositiondefinitions"
)

func (c *Client) GetCompositionDefinition(uid string, namespace string) (*coreprovv1.CompositionDefinition, error) {
	li, err := c.dynamic.Resource(schema.GroupVersionResource{
		Group:    CompositionDefinitionGroup,
		Version:  CompositionDefinitionVersion,
		Resource: CompositionDefinitionResource,
	}).Namespace(namespace).List(context.Background(), v1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list composition definitions: %v", err)
	}

	for _, item := range li.Items {
		if string(item.GetUID()) == uid {
			var compDef coreprovv1.CompositionDefinition
			err := runtime.DefaultUnstructuredConverter.FromUnstructured(item.Object, &compDef)
			return &compDef, err
		}
	}

	return nil, errors.NewNotFound(schema.GroupResource{
		Group:    CompositionDefinitionGroup,
		Resource: CompositionDefinitionResource,
	}, uid)
}

// GetPullSecretCredential resolves spec.chart.credentials.pullSecretRef of a definition living in
// cdNamespace (exact registry host of chartURL, opt-in cross-namespace, no plain http, no insecure
// TLS; see core-provider pkg/pullsecret). Its errors carry the host, the Secret and the auths KEYS,
// never a value.
func (c *Client) GetPullSecretCredential(ref coreprovv1.PullSecretReference, cdNamespace, chartURL string, insecureSkipVerifyTLS bool) (pullsecret.Credential, error) {
	return pullsecret.Resolve(context.Background(), c.dynamic,
		pullsecret.Ref{Name: ref.Name, Namespace: ref.Namespace}, cdNamespace, chartURL, insecureSkipVerifyTLS)
}

// GetPassword reads the password of spec.chart.credentials.passwordRef of a definition living in cdNamespace, under
// the rules for such a Secret that are on (core-provider pkg/pullsecret, reference.go).
func (c *Client) GetPassword(selector rtv1.SecretKeySelector, cdNamespace, chartURL string, insecureSkipVerifyTLS bool) (string, error) {
	return pullsecret.Password(context.Background(), c.dynamic, pullsecret.PasswordUse{
		Ref: pullsecret.Ref{Name: selector.Name, Namespace: selector.Namespace}, Key: selector.Key,
		DefinitionNamespace: cdNamespace, ChartURL: chartURL, InsecureSkipVerifyTLS: insecureSkipVerifyTLS,
	}, func() (string, error) { return c.GetSecret(selector) })
}

func (c *Client) GetSecret(selector rtv1.SecretKeySelector) (string, error) {
	sec, err := c.dynamic.Resource(schema.GroupVersionResource{
		Version:  "v1",
		Resource: "secrets",
		Group:    "",
	}).Namespace(selector.Namespace).Get(context.Background(), selector.Name, v1.GetOptions{})
	if err != nil {
		return "", errors.NewNotFound(schema.GroupResource{
			Resource: "secrets",
		}, selector.Name)
	}
	var secret corev1.Secret
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(sec.Object, &secret); err != nil {
		return "", fmt.Errorf("failed to convert secret: %v", err)
	}

	return string(secret.Data[selector.Key]), nil
}
