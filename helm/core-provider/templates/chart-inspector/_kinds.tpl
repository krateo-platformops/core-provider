{{/*
The kinds chart-inspector may read when chartInspector.kinds.mode is "on", by name: every kind that Kubernetes itself
serves and that can be read, then chartInspector.kinds.additional. Names only: no "*", and no
subresource, which would be written with a "/".
A kind a cluster does not serve does no harm here. The kinds of CRDs are not in it: core-provider keeps a role of its
own for them (internal/controllers/inspectorkinds).
TestBuiltinKindsAreListed compares the list with what a real API server serves.
*/}}
{{- define "chart-inspector.listedKinds" -}}
- apiGroups: [""]
  resources: [componentstatuses, configmaps, endpoints, events, limitranges, namespaces, nodes, persistentvolumeclaims, persistentvolumes, pods, podtemplates, replicationcontrollers, resourcequotas, secrets, serviceaccounts, services]
- apiGroups: [admissionregistration.k8s.io]
  resources: [mutatingadmissionpolicies, mutatingadmissionpolicybindings, mutatingwebhookconfigurations, validatingadmissionpolicies, validatingadmissionpolicybindings, validatingwebhookconfigurations]
- apiGroups: [apiextensions.k8s.io]
  resources: [customresourcedefinitions]
- apiGroups: [apiregistration.k8s.io]
  resources: [apiservices]
- apiGroups: [apps]
  resources: [controllerrevisions, daemonsets, deployments, replicasets, statefulsets]
- apiGroups: [autoscaling]
  resources: [horizontalpodautoscalers]
- apiGroups: [batch]
  resources: [cronjobs, jobs]
- apiGroups: [certificates.k8s.io]
  resources: [certificatesigningrequests, clustertrustbundles, podcertificaterequests]
- apiGroups: [coordination.k8s.io]
  resources: [leasecandidates, leases]
- apiGroups: [discovery.k8s.io]
  resources: [endpointslices]
- apiGroups: [events.k8s.io]
  resources: [events]
- apiGroups: [flowcontrol.apiserver.k8s.io]
  resources: [flowschemas, prioritylevelconfigurations]
- apiGroups: [internal.apiserver.k8s.io]
  resources: [storageversions]
- apiGroups: [networking.k8s.io]
  resources: [ingressclasses, ingresses, ipaddresses, networkpolicies, servicecidrs]
- apiGroups: [node.k8s.io]
  resources: [runtimeclasses]
- apiGroups: [policy]
  resources: [poddisruptionbudgets]
- apiGroups: [rbac.authorization.k8s.io]
  resources: [clusterrolebindings, clusterroles, rolebindings, roles]
- apiGroups: [resource.k8s.io]
  resources: [deviceclasses, devicetaintrules, resourceclaims, resourceclaimtemplates, resourcepoolstatusrequests, resourceslices]
- apiGroups: [scheduling.k8s.io]
  resources: [podgroups, priorityclasses, workloads]
- apiGroups: [storage.k8s.io]
  resources: [csidrivers, csinodes, csistoragecapacities, storageclasses, volumeattachments, volumeattributesclasses]
- apiGroups: [storagemigration.k8s.io]
  resources: [storageversionmigrations]
{{- range (.Values.chartInspector.kinds | default dict).additional }}
- apiGroups: [{{ .apiGroup | quote }}]
  resources: {{ .resources | toJson }}
{{- end }}
{{- end }}

{{- /* off, report or on. */}}
{{- define "chart-inspector.kindsMode" -}}
{{- $mode := (.Values.chartInspector.kinds | default dict).mode | default "off" -}}
{{- if and (eq $mode "on") (not .Values.serviceAccount.create) -}}
{{- fail "chartInspector.kinds.mode \"on\" needs serviceAccount.create true: otherwise chart-inspector runs under the same ServiceAccount as core-provider and has its rights too" -}}
{{- end -}}
{{- $mode -}}
{{- end }}

{{- /* The ClusterRole core-provider writes for the kinds of CRDs, and the binding to it. */}}
{{- define "chart-inspector.crdKindsRoleName" -}}
{{ include "chart-inspector.fullname" . }}-{{ .Release.Namespace }}-crds
{{- end }}
