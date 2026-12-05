package generation

import (
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MEASUREMENT, not a claim: what UpdateStatus (the path that gives an existing CRD a changed baseline
// status schema, such as the new status.firstReadyTime) does to the unserved `vacuum` storage version.
// It loops over EVERY version that has a schema, vacuum included, so the vacuum version's permissive
// status (x-kubernetes-preserve-unknown-fields) is replaced by the generated one. The test records
// that, so a change to it is visible.
func TestUpdateStatus_VacuumVersionStatusAfterABaselineChange(t *testing.T) {
	served := apiextensionsv1.CustomResourceDefinitionVersion{
		Name: "v1-0-0", Served: true, Storage: false,
		Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
			Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{"status": {Type: "object"}}}},
	}
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "foos.example.test"},
		Spec:       apiextensionsv1.CustomResourceDefinitionSpec{Versions: []apiextensionsv1.CustomResourceDefinitionVersion{served, vacuumVersion()}},
	}
	fresh := apiextensionsv1.CustomResourceDefinitionVersion{
		Name: "v1-0-0",
		Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
			Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{"status": {Type: "object",
				Properties: map[string]apiextensionsv1.JSONSchemaProps{"firstReadyTime": {Type: "string", Format: "date-time"}}}}}},
	}
	if err := UpdateStatus(crd, fresh); err != nil {
		t.Fatal(err)
	}
	for _, v := range crd.Spec.Versions {
		st := v.Schema.OpenAPIV3Schema.Properties["status"]
		if _, ok := st.Properties["firstReadyTime"]; !ok {
			t.Errorf("version %s did not receive status.firstReadyTime", v.Name)
		}
		t.Logf("version %s: status preserveUnknownFields=%v", v.Name, st.XPreserveUnknownFields != nil && *st.XPreserveUnknownFields)
	}
	vac := crd.Spec.Versions[1]
	if vac.Name != VacuumVersionName {
		t.Fatalf("control: version 1 is %q, not vacuum", vac.Name)
	}
	st := vac.Schema.OpenAPIV3Schema.Properties["status"]
	if st.XPreserveUnknownFields != nil && *st.XPreserveUnknownFields {
		t.Log("MEASURED: vacuum keeps its permissive status")
	} else {
		t.Log("MEASURED: vacuum's status is REPLACED by the generated one and loses x-kubernetes-preserve-unknown-fields; " +
			"UpdateStatus does this on every baseline change, not only for firstReadyTime. Recorded, not asserted: whether vacuum " +
			"should keep a permissive status is a separate decision.")
	}
}
