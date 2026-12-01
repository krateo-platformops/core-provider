package v1alpha1

// CredentialSecret returns the namespace and name of the Secret the chart credential is read from:
// passwordRef's or pullSecretRef's, whichever the definition sets. ok is false when the chart names
// no credential Secret. It is nil-safe, so callers need no Credentials != nil guard, and it never
// dereferences a nil passwordRef (a definition using pullSecretRef has none).
func (c *ChartInfo) CredentialSecret() (namespace, name string, ok bool) {
	if c == nil || c.Credentials == nil {
		return "", "", false
	}
	return c.Credentials.SecretRef()
}

// SecretRef: see ChartInfo.CredentialSecret.
func (c *Credentials) SecretRef() (namespace, name string, ok bool) {
	if c == nil {
		return "", "", false
	}
	switch {
	case c.PullSecretRef != nil && c.PullSecretRef.Namespace != "" && c.PullSecretRef.Name != "":
		return c.PullSecretRef.Namespace, c.PullSecretRef.Name, true
	case c.PasswordRef != nil && c.PasswordRef.Namespace != "" && c.PasswordRef.Name != "":
		return c.PasswordRef.Namespace, c.PasswordRef.Name, true
	}
	return "", "", false
}
