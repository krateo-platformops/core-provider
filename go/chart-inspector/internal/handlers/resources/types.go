package resources

type Resource struct {
	Group     string `json:"group"`
	Version   string `json:"version"`
	Resource  string `json:"resource"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	// Verbs the composition SA needs on this resource. The tracer sets [get,list,watch] for a
	// collection read (a Helm `lookup` of a set) and ["*"] for a named observation. Optional:
	// absent means ["*"] (an older inspector), so consumers stay backward-compatible.
	Verbs []string `json:"verbs,omitempty"`
	// RoleRef is the role a RoleBinding or ClusterRoleBinding names, read from the rendered manifest
	// (#942). Set ONLY for those two kinds. Optional and additive: absent means unknown (an older
	// inspector, a non-binding, or a binding whose manifest was not readable), and a consumer must not
	// guess it.
	RoleRef *RoleRef `json:"roleRef,omitempty"`
}

// RoleRef is a binding's roleRef as rendered.
type RoleRef struct {
	APIGroup string `json:"apiGroup,omitempty"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
}
