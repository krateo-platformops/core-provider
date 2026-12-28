package archive

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/pullsecret"
	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"

	"github.com/krateo-platformops/plumbing/versionname"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/krateo-platformops/unstructured-runtime/pkg/pluralizer"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

type CompositionDefinitionInfo struct {
	Namespace string
	Name      string
	GVR       schema.GroupVersionResource
	// Annotations are the CompositionDefinition's own annotations, as read by Get. Nil when the
	// definition object was not read (the label-only shortcut), so a reader must treat nil as unknown.
	Annotations map[string]string
	// Generation and UID are the definition object's own. Generation moves with every change to its
	// spec -- the chart's url, repo, version, credentials reference, TLS setting -- which is exactly
	// what chart-inspector reads off the definition to render (go/chart-inspector
	// handlers/resources/get/resources.go), so it is an input of the derived-RBAC cache key (#697).
	// Zero when the definition object was not read.
	Generation int64
	UID        types.UID
}

type Auth struct {
	Username string
	Password string
}

type Info struct {
	// URL of the helm chart package that is being requested.
	URL string `json:"url"`

	// Version of the chart release to RENDER: the chart recorded for the requesting controller's own
	// version (#461). For the controller of the definition's current version it is spec.chart.version.
	Version string `json:"version,omitempty"`

	// DefinitionVersion is the CompositionDefinition's CURRENT spec.chart.version, whichever
	// controller asks. It differs from Version only for a controller of an older version, and it is
	// what isVersionMigrationHandover compares against: a retiring controller seeing an instance leave
	// its selector must recognise the move to the CURRENT version, and comparing its own chart
	// instead would read a migration as a genuine delete and uninstall (#461).
	DefinitionVersion string `json:"definitionVersion,omitempty"`

	// HoldsInstances says the CompositionDefinition leaves its compositions on the version they are on:
	// upgradePolicy Paused, or Manual without an approval of DefinitionVersion. An older (or, after a way
	// back, newer) version's controller then serves them for as long as that lasts (#1029).
	HoldsInstances bool `json:"holdsInstances,omitempty"`

	// ChartDigest is the digest of the chart this controller RENDERS (Version): the OCI manifest digest
	// the CompositionDefinition recorded for it ("" when unset: it is optional). For the controller of the
	// definition's current version that is spec.chart.digest; for an older version's controller it is the
	// digest recorded with that version's chart (status.managed.versionInfo[].chart.digest), never the
	// current spec's, which names another build (core-provider#846). With it set every fetch of the
	// chart is by digest. It is also an input of the RBAC grant digest (docs/design/rbac-grant-contract.md).
	ChartDigest string `json:"chartDigest,omitempty"`

	// DefinitionChartDigest is the CompositionDefinition's CURRENT spec.chart.digest, whichever
	// controller asks: the pin of the chart DefinitionVersion names, which chart-inspector renders.
	DefinitionChartDigest string `json:"definitionChartDigest,omitempty"`

	// Repo is the repository name.
	Repo string `json:"repo,omitempty"`

	// Auth is the credentials to access the chart registry, if needed.
	Auth *Auth `json:"auth,omitempty"`

	// InsecureSkipTLSverify indicates whether to skip TLS verification.
	InsecureSkipTLSverify bool `json:"insecureSkipTLSverify,omitempty"`

	// CompositionDefinitionInfo is the information about the composition definition.
	CompositionDefinitionInfo *CompositionDefinitionInfo `json:"compositionDefinitionInfo,omitempty"`
}

func (i *Info) IsOCI() bool {
	return strings.HasPrefix(i.URL, "oci://")
}

func (i *Info) IsTGZ() bool {
	return strings.HasSuffix(i.URL, ".tgz")
}

func (i *Info) IsHTTP() bool {
	return strings.HasPrefix(i.URL, "http://") || strings.HasPrefix(i.URL, "https://")
}

type Getter interface {
	Get(un *unstructured.Unstructured) (*Info, error)
	// Locate returns what Get does except the registry credentials, and reads no Secret: the
	// composition's definition, its chart URL/version/repo, and the definition's identity. For callers
	// that never fetch the chart. A composition's Delete is one (#402): it must finish even when the
	// chart's passwordRef Secret is gone, and the uninstall needs none of the chart's content.
	Locate(un *unstructured.Unstructured) (*Info, error)
	WithLogger(logger logging.Logger) Getter
}

func Static(chart string) Getter {
	return staticGetter{chartName: chart}
}

func Dynamic(cfg *rest.Config, pluralizer pluralizer.PluralizerInterface) (Getter, error) {
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}

	return &dynamicGetter{
		dynamicClient: dyn,
		logger:        logging.NewNopLogger(),
		pluralizer:    pluralizer,
	}, nil
}

var _ Getter = (*staticGetter)(nil)

type staticGetter struct {
	chartName string
}

func (pig staticGetter) WithLogger(logger logging.Logger) Getter {
	return &staticGetter{
		chartName: pig.chartName,
	}
}

func (pig staticGetter) Locate(un *unstructured.Unstructured) (*Info, error) { return pig.Get(un) }

func (pig staticGetter) Get(_ *unstructured.Unstructured) (*Info, error) {
	return &Info{
		URL: pig.chartName,
	}, nil
}

var _ Getter = (*dynamicGetter)(nil)

type dynamicGetter struct {
	dynamicClient dynamic.Interface
	logger        logging.Logger
	pluralizer    pluralizer.PluralizerInterface
}

func (g *dynamicGetter) WithLogger(logger logging.Logger) Getter {
	if logger == nil {
		logger = logging.NewNopLogger()
	}
	return &dynamicGetter{
		dynamicClient: g.dynamicClient,
		logger:        logger,
		pluralizer:    g.pluralizer,
	}
}

func (g *dynamicGetter) Get(uns *unstructured.Unstructured) (*Info, error) { return g.get(uns, true) }

func (g *dynamicGetter) Locate(uns *unstructured.Unstructured) (*Info, error) {
	return g.get(uns, false)
}

// get is Get, and with withCredentials false it is Locate: the passwordRef Secret is not read and
// Info.Auth is nil.
func (g *dynamicGetter) get(uns *unstructured.Unstructured, withCredentials bool) (*Info, error) {
	if uns == nil {
		return nil, fmt.Errorf("unstructured object is nil")
	}
	gvr, err := g.pluralizer.GVKtoGVR(uns.GroupVersionKind())
	if err != nil {
		return nil, fmt.Errorf("error getting GVR for Kind: '%v', Group: '%v, Version: '%v': %w", uns.GroupVersionKind().Kind, uns.GroupVersionKind().Group, uns.GroupVersionKind().Version, err)
	}

	var cdInfo *CompositionDefinitionInfo
	lbl := uns.GetLabels()
	if lbl != nil {
		var gvr schema.GroupVersionResource
		group, ok := lbl[compositionMeta.CompositionDefinitionGroupLabel]
		if ok && group != "" {
			gvr.Group = group
		}
		version, ok := lbl[compositionMeta.CompositionDefinitionVersionLabel]
		if ok && version != "" {
			gvr.Version = version
		}
		resource, ok := lbl[compositionMeta.CompositionDefinitionResourceLabel]
		if ok && resource != "" {
			gvr.Resource = resource
		}

		name := lbl[compositionMeta.CompositionDefinitionNameLabel]

		namespace := lbl[compositionMeta.CompositionDefinitionNamespaceLabel]

		if len(gvr.Group) > 0 && len(gvr.Resource) > 0 && len(gvr.Version) > 0 && len(name) > 0 && len(namespace) > 0 {
			g.logger.Debug("Using labels to get composition definition", "compositionDefinitionName", name, "compositionDefinitionNamespace", namespace, "gvr", gvr.String())
			cdInfo = &CompositionDefinitionInfo{
				Name:      name,
				Namespace: namespace,
				GVR:       gvr,
			}
		}
	}

	var compositionDefinition *unstructured.Unstructured
	if cdInfo != nil {
		g.logger.Debug("Getting composition definition", "compositionDefinitionName", cdInfo.Name, "compositionDefinitionNamespace", cdInfo.Namespace, "compositionDefinitionGVR", cdInfo.GVR.String())
		compositionDefinition, err = g.dynamicClient.Resource(cdInfo.GVR).
			Namespace(cdInfo.Namespace).
			Get(context.Background(), cdInfo.Name, metav1.GetOptions{})
		if err != nil {
			g.logger.Warn("Error getting composition definition", "error", err.Error(), "compositionDefinitionName", cdInfo.Name, "compositionDefinitionNamespace", cdInfo.Namespace, "gvr", cdInfo.GVR.String())
			compositionDefinition = nil
		}
		if compositionDefinition != nil {
			version, kind, err := getChartVersionKind(compositionDefinition)
			switch {
			case err == nil:
			case !withCredentials && errors.Is(err, errDefinitionStatusUnset):
				// Locate, which a composition's Delete uses (#419). The labels name this definition
				// exactly (name, namespace, GVR); with no status there is nothing to check them
				// against, and the check is all status is used for here. What Delete decides from
				// this definition does not read its status: isVersionMigrationHandover compares
				// against DefinitionVersion, its spec.chart.version (read below), and the RBAC
				// fallback needs only its identity. So trusting the labels is safe in BOTH
				// directions whether or not the definition was ever Available.
				//
				// Do not justify this with "a definition with no status never became Available":
				// that is false. A definition recreated (its CRD reinstalled, or restored from a
				// backup that drops status) has no status while its compositions and releases
				// exist, and a remote spoke's shadow copy is created before its status is written
				// (remoteseed.go). If a migration is in flight then, the definition's spec already
				// names the new version, so the handover is still detected.
				//
				// Failing here instead deadlocked: the definition's Delete waits for its
				// compositions, and the composition's Delete needed this status, which a definition
				// deleted before its first status write never gets. Get (Create/Update) still
				// requires it.
				g.logger.Debug("Composition definition has no status yet; trusting the composition's labels to locate it for teardown",
					"compositionDefinitionName", cdInfo.Name, "compositionDefinitionNamespace", cdInfo.Namespace)
				break
			default:
				return nil, fmt.Errorf("error getting chart version and kind from composition definition '%s' in namespace '%s': %w", cdInfo.Name, cdInfo.Namespace, err)
			}
			if err == nil && (version != uns.GetLabels()[compositionMeta.CompositionVersionLabel] || kind != uns.GetKind()) {
				g.logger.Warn("Labels do not match composition definition", "compositionDefinitionName", cdInfo.Name, "compositionDefinitionNamespace", cdInfo.Namespace, "gvr", gvr.String(), "expectedVersion", uns.GetLabels()[compositionMeta.CompositionVersionLabel], "foundVersion", version, "expectedKind", uns.GetKind(), "foundKind", kind)
				compositionDefinition = nil
			}
		}
	}

	if compositionDefinition == nil {
		// Search for the composition definition in the namespace of the unstructured object
		g.logger.Debug("Searching for composition definition")
		compositionDefinition, err = g.searchCompositionDefinition(gvr, uns)
		if err != nil {
			return nil, fmt.Errorf("error searching for composition definition in namespace '%s': %w", uns.GetNamespace(), err)
		}
	}

	// #461 (Diego, 2026-11-13): render the chart recorded for THIS controller's version, not the
	// definition's current spec.chart. The informer delivers instances at the controller's own
	// version, so uns's version is it.
	chart, err := chartForVersion(compositionDefinition, uns.GroupVersionKind().Version)
	switch {
	case err == nil:
	case !withCredentials && errors.Is(err, errNoChartForVersion):
		// Locate (a composition's Delete, #402/#419) never fetches the chart: it needs the
		// definition's identity and DefinitionVersion for the migration-handover check. A version
		// with no recorded chart must not block a deletion, so the chart is left empty here; Get,
		// which renders, still refuses.
		g.logger.Debug("No chart recorded for this version; Locate does not need one", "compositionDefinitionName", compositionDefinition.GetName(), "version", uns.GroupVersionKind().Version)
	default:
		g.logger.Debug("Resolving the chart for this controller's version", "error", err.Error(), "compositionDefinitionName", compositionDefinition.GetName(), "compositionDefinitionNamespace", compositionDefinition.GetNamespace(), "version", uns.GroupVersionKind().Version)
		return nil, err
	}
	definitionVersion, _, err := unstructured.NestedString(compositionDefinition.UnstructuredContent(), "spec", "chart", "version")
	if err != nil {
		return nil, fmt.Errorf("resolving 'spec.chart.version': %w", err)
	}
	packageUrl, repo, packageVersion := chart.url, chart.repo, chart.version
	if packageUrl == "" && withCredentials {
		return nil, fmt.Errorf("missing chart url in definition for '%v' in namespace: %s", gvr, uns.GetNamespace())
	}
	g.logger.Debug("PackageUrl for", "compositionDefinitionName", compositionDefinition.GetName(), "compositionDefinitionNamespace", compositionDefinition.GetNamespace(), "url", packageUrl, "chartVersion", packageVersion, "from", chart.source)

	username, passwordRef := chart.username, chart.passwordRef
	var password string
	if withCredentials && (passwordRef != nil || chart.pullSecretRef != nil) && chart.source == sourceSpec && referenceRefused(compositionDefinition) {
		// core-provider judged this very reference. A controller started before a rule was turned on does not
		// know it yet: core-provider gives it its settings when it deploys, which it does not for a refused
		// definition. (A definition on a remote target has no Ready there; its Secret's copy is removed instead.)
		return nil, &pullsecret.Refusal{Reference: "spec.chart.credentials",
			Conditions: []string{"the CompositionDefinition reads Ready=False/" + reasonSecretReferenceRefused + ", and its message says why"}}
	}
	if chart.pullSecretRef != nil && withCredentials {
		if passwordRef != nil || username != "" {
			// CEL refuses this at admission; an object that predates it is refused here too, never
			// resolved with one form winning. (Locate reads no credential, so it is not blocked by it.)
			return nil, errors.New("spec.chart.credentials sets pullSecretRef together with username/passwordRef: set one form")
		}
		// spec.chart.credentials.pullSecretRef: a dockerconfigjson Secret, matched by the exact registry
		// host of the chart url. The error names the host, the Secret and the auths KEYS, never a
		// value (pkg pullsecret), so it is safe to log and to carry into a condition.
		cred, err := pullsecret.Resolve(context.Background(), g.dynamicClient,
			pullsecret.Ref{Name: chart.pullSecretRef["name"], Namespace: chart.pullSecretRef["namespace"]},
			compositionDefinition.GetNamespace(), packageUrl, chart.insecureSkipVerifyTLS)
		if err != nil {
			g.logger.Debug("Failed to resolve the chart pull secret", "error", err.Error(), "compositionDefinitionName", compositionDefinition.GetName(), "compositionDefinitionNamespace", compositionDefinition.GetNamespace())
			return nil, err
		}
		username, password = cred.Username, cred.Password
	}
	if passwordRef != nil && withCredentials {
		password, err = pullsecret.Password(context.Background(), g.dynamicClient, pullsecret.PasswordUse{
			Ref: pullsecret.Ref{Name: passwordRef["name"], Namespace: passwordRef["namespace"]}, Key: passwordRef["key"],
			DefinitionNamespace: compositionDefinition.GetNamespace(), ChartURL: packageUrl, InsecureSkipVerifyTLS: chart.insecureSkipVerifyTLS,
		}, func() (string, error) {
			return GetSecret(context.Background(), g.dynamicClient, SecretKeySelector{
				Name:      passwordRef["name"],
				Namespace: passwordRef["namespace"],
				Key:       passwordRef["key"],
			})
		})
		if err != nil {
			// The definition's identity, not the passwordRef: the error already names the Secret it could
			// not read, and nothing derived from a credential reference belongs in a log line.
			g.logger.Debug("Failed to resolve the chart registry credentials", "error", err.Error(), "compositionDefinitionName", compositionDefinition.GetName(), "compositionDefinitionNamespace", compositionDefinition.GetNamespace())
			return nil, err
		}
	}
	insecureSkipTLSverify := chart.insecureSkipVerifyTLS

	compositionDefinitionGVR, err := g.pluralizer.GVKtoGVR(compositionDefinition.GroupVersionKind())
	if err != nil {
		g.logger.Debug("Converting GVK to GVR for composition definition", "error", err.Error(), "compositionDefinitionName", compositionDefinition.GetName(), "compositionDefinitionNamespace", compositionDefinition.GetNamespace())
		return nil, fmt.Errorf("converting GVK to GVR for composition definition: %w", err)
	}

	definitionDigest, _, err := unstructured.NestedString(compositionDefinition.UnstructuredContent(), "spec", "chart", "digest")
	if err != nil {
		return nil, fmt.Errorf("resolving 'spec.chart.digest': %w", err)
	}

	return &Info{
		URL:                   packageUrl,
		ChartDigest:           chart.digest,
		DefinitionChartDigest: definitionDigest,
		Version:               packageVersion,
		DefinitionVersion:     definitionVersion,
		HoldsInstances:        holdsInstances(compositionDefinition, definitionVersion),
		Repo:                  repo,
		Auth:                  authOrNil(withCredentials, username, password),
		InsecureSkipTLSverify: insecureSkipTLSverify,
		CompositionDefinitionInfo: &CompositionDefinitionInfo{
			Name:        compositionDefinition.GetName(),
			Namespace:   compositionDefinition.GetNamespace(),
			GVR:         compositionDefinitionGVR,
			Annotations: annotationsOf(compositionDefinition),
			Generation:  compositionDefinition.GetGeneration(),
			UID:         compositionDefinition.GetUID(),
		},
	}, nil
}

// Values of the CompositionDefinition's spec.upgradePolicy and the annotation that approves a migration
// (core-provider, apis/compositiondefinitions/v1alpha1: the two modules import neither each other nor a
// shared package; TestHoldsInstancesMatchesCoreProvider reads them there).
const (
	upgradePolicyManual           = "Manual"
	upgradePolicyPaused           = "Paused"
	annotationKeyUpgradeToVersion = "krateo.io/upgrade-to-version"
)

// holdsInstances is the opposite of core-provider's MigrationApproved for the definition's current version:
// Paused never migrates, Manual only when the annotation names the version the CRD serves for it, and
// anything else always does.
func holdsInstances(cd *unstructured.Unstructured, definitionVersion string) bool {
	policy, _, _ := unstructured.NestedString(cd.UnstructuredContent(), "spec", "upgradePolicy")
	switch policy {
	case upgradePolicyPaused:
		return true
	case upgradePolicyManual:
		return cd.GetAnnotations()[annotationKeyUpgradeToVersion] != versionname.ForChart(definitionVersion)
	}
	return false
}

type SecretKeySelector struct {
	Name      string
	Namespace string
	Key       string
}

func GetSecret(ctx context.Context, client dynamic.Interface, secretKeySelector SecretKeySelector) (string, error) {
	gvr := schema.GroupVersionResource{
		Group:    "",
		Version:  "v1",
		Resource: "secrets",
	}

	sec, err := client.Resource(gvr).Namespace(secretKeySelector.Namespace).Get(ctx, secretKeySelector.Name, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	data, _, err := unstructured.NestedMap(sec.Object, "data")
	if err != nil {
		return "", err
	}
	bsec := data[secretKeySelector.Key].(string)
	bkey, err := base64.StdEncoding.DecodeString(bsec)
	if err != nil {
		return "", fmt.Errorf("failed to decode secret key: %w", err)
	}
	return string(bkey), nil
}

func (g *dynamicGetter) searchCompositionDefinition(gvr schema.GroupVersionResource, mg *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	gvrForDefinitions := schema.GroupVersionResource{
		Group:    "core.krateo.io",
		Version:  "v1alpha1",
		Resource: "compositiondefinitions",
	}
	all, err := g.dynamicClient.Resource(gvrForDefinitions).
		List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return nil, err
	}

	tot := len(all.Items)
	if tot == 0 {
		return nil,
			fmt.Errorf("no definition found for '%v' in namespace: %s", gvr.String(), mg.GetNamespace())
	}

	compositionDefinition := &all.Items[0]
	if tot > 1 {
		instanceLabels := mg.GetLabels()
		found := false

		// 1. Authoritative: the definition-ref labels stamped on the composition instance.
		// These identify the owning CompositionDefinition by name+namespace and survive
		// chart-version bumps, unlike the composition-version label which is only migrated
		// by a successful reconcile.
		refName := instanceLabels[compositionMeta.CompositionDefinitionNameLabel]
		refNamespace := instanceLabels[compositionMeta.CompositionDefinitionNamespaceLabel]
		if refName != "" && refNamespace != "" {
			refMatched := false
			for i := range all.Items {
				el := &all.Items[i]
				if el.GetName() != refName || el.GetNamespace() != refNamespace {
					continue
				}
				refMatched = true
				// The ref labels identify the owner by name+namespace only: guard against
				// them pointing at a definition serving a DIFFERENT kind (mislabeled
				// instance, name reuse after delete/recreate), which would fetch the
				// wrong chart. An unreadable status kind is treated as a mismatch.
				_, kind, kindErr := getChartVersionKind(el)
				if kindErr != nil || kind != mg.GetKind() {
					g.logger.Warn("Definition-ref labels point at a composition definition of a different kind, falling back to version/kind matching", "compositionDefinitionName", refName, "compositionDefinitionNamespace", refNamespace, "expectedKind", mg.GetKind(), "foundKind", kind, "gvr", gvr.String())
					break
				}
				compositionDefinition = el
				g.logger.Debug("Resolved composition definition via definition-ref labels", "compositionDefinitionName", refName, "compositionDefinitionNamespace", refNamespace, "gvr", gvr.String())
				found = true
				break
			}
			if !refMatched {
				// Stale labels are possible: fall through to version/kind matching.
				g.logger.Debug("Definition-ref labels did not match any composition definition, falling back to version/kind matching", "compositionDefinitionName", refName, "compositionDefinitionNamespace", refNamespace, "gvr", gvr.String())
			}
		}

		// 2. Exact match on chart version + kind (previous behavior).
		if !found {
			for i := range all.Items {
				el := &all.Items[i]
				version, kind, err := getChartVersionKind(el)
				if err != nil {
					g.logger.Debug("Failed to get chart version and kind", "error", err.Error(), "compositionDefinitionName", el.GetName(), "compositionDefinitionNamespace", el.GetNamespace(), "gvr", gvr.String())
					continue
				}
				if version == instanceLabels[compositionMeta.CompositionVersionLabel] && kind == mg.GetKind() {
					compositionDefinition = el
					g.logger.Debug("Found matching composition definition", "compositionDefinitionName", el.GetName(), "compositionDefinitionNamespace", el.GetNamespace(), "gvr", gvr.String())
					found = true
					break
				}
			}
		}

		// 3. Last resort: a single definition serving this kind. During a chart-version bump
		// the definition's status version moves ahead of the instance's composition-version
		// label (which only a successful reconcile would migrate), so an exact version match
		// can never succeed and reconciliation wedges. Tolerate the skew when the owner is
		// unambiguous.
		//
		// This tier tolerates version SKEW, not label ABSENCE, and the distinction matters more
		// than it looks. Read on its own it suggests the krateo.io/composition-version label is
		// optional -- resolution clearly succeeds here without a matching one -- which in turn
		// suggests the charts' Kubernetes >= 1.36 floor (the MutatingAdmissionPolicy that stamps
		// that label) could be lowered. It cannot.
		//
		// Everything in this function runs DOWNSTREAM of the controller's ListWatcher, which
		// carries an exact-equality requirement on that same label: see main.go
		// (labels.NewRequirement(CompositionVersionLabel, selection.Equals, ...)) feeding the
		// ListWatcher's LabelSelector. An instance with no label is never delivered, so this
		// tier never runs for one. It rescues an instance whose label is present but stale; it
		// cannot rescue an instance whose label was never written.
		//
		// Noted here rather than only in helm/core-provider/Chart.yaml because this is where a
		// reader checking whether the floor is load-bearing actually lands, and the answer this
		// code appears to give in isolation is the wrong one.
		var sameKind []*unstructured.Unstructured
		unread := 0
		if !found {
			for i := range all.Items {
				el := &all.Items[i]
				_, kind, err := getChartVersionKind(el)
				if err != nil {
					unread++
					continue
				}
				if kind == mg.GetKind() {
					sameKind = append(sameKind, el)
				}
			}
			if len(sameKind) == 1 {
				compositionDefinition = sameKind[0]
				g.logger.Warn("Resolved composition definition by unique kind, tolerating composition-version label skew", "compositionDefinitionName", compositionDefinition.GetName(), "compositionDefinitionNamespace", compositionDefinition.GetNamespace(), "expectedVersion", instanceLabels[compositionMeta.CompositionVersionLabel], "kind", mg.GetKind(), "gvr", gvr.String())
				found = true
			}
		}

		if !found {
			return nil,
				noDefinitionChosen(mg.GetKind(), instanceLabels[compositionMeta.CompositionVersionLabel], tot, unread, sameKind)
		}
	}

	g.logger.Debug("Using composition definition", "compositionDefinitionName", compositionDefinition.GetName(), "compositionDefinitionNamespace", compositionDefinition.GetNamespace(), "gvr", gvr.String())

	return compositionDefinition, nil
}

// noDefinitionChosen says why none of the tot definitions could be chosen (#341). The text used to be "too
// many definitions", also when the reason was the opposite: on a fresh install no definition has a status
// yet, so none says what it serves.
func noDefinitionChosen(kind, version string, tot, unread int, sameKind []*unstructured.Unstructured) error {
	unknown := ""
	if unread > 0 {
		unknown = fmt.Sprintf("; %d of them don't say yet what they serve (no status.apiVersion or status.kind)", unread)
	}
	if len(sameKind) == 0 {
		return fmt.Errorf("none of the %d composition definitions is known to serve kind %s%s", tot, kind, unknown)
	}
	names := make([]string, 0, len(sameKind))
	for _, d := range sameKind {
		names = append(names, d.GetNamespace()+"/"+d.GetName())
	}
	sort.Strings(names)
	return fmt.Errorf("%d of %d composition definitions serve kind %s and none of them version %q, so the right one is not known: %s%s",
		len(sameKind), tot, kind, version, strings.Join(names, ", "), unknown)
}

// errDefinitionStatusUnset marks a CompositionDefinition whose status core-provider has not written
// yet (no status.apiVersion / status.kind): it never became Available. Distinct from a status that is
// present but malformed, which stays a hard error.
var errDefinitionStatusUnset = errors.New("the composition definition's status is not set yet")

func getChartVersionKind(el *unstructured.Unstructured) (string, string, error) {
	apiversion, ok, err := unstructured.NestedString(el.UnstructuredContent(), "status", "apiVersion")
	if err != nil {
		return "", "", fmt.Errorf("failed to resolve 'status.apiVersion': %w", err)
	}
	if !ok {
		return "", "", fmt.Errorf("missing 'status.apiVersion': %w", errDefinitionStatusUnset)
	}
	versionSplit := strings.Split(apiversion, "/")
	if len(versionSplit) != 2 {
		return "", "", fmt.Errorf("invalid format for 'status.apiVersion'")
	}
	kind, ok, err := unstructured.NestedString(el.UnstructuredContent(), "status", "kind")
	if err != nil {
		return "", "", fmt.Errorf("failed to resolve 'status.kind': %w", err)
	}
	if !ok {
		return "", "", fmt.Errorf("missing 'status.kind': %w", errDefinitionStatusUnset)
	}

	version := versionSplit[1]
	return version, kind, nil
}

// authOrNil is the registry credentials, or nil for Locate, which reads none.
func authOrNil(withCredentials bool, username, password string) *Auth {
	if !withCredentials {
		return nil
	}
	return &Auth{Username: username, Password: password}
}

// errNoChartForVersion: the definition records no chart for the requesting controller's version. A
// controller must not render some OTHER version's chart in its place (#461), so this is an error.
var errNoChartForVersion = errors.New("the composition definition records no chart for this controller's version")

// sourceSpec is resolvedChart.source of the chart in the definition's spec.
const sourceSpec = "spec.chart"

// reasonSecretReferenceRefused is core-provider's Ready reason for a definition whose Secret reference may not be
// used (go/core-provider internal/cdreason; TestRefusedReasonIsCoreProviders reads it there).
const reasonSecretReferenceRefused = "SecretReferenceRefused"

// referenceRefused reports whether the definition reads Ready=False/SecretReferenceRefused.
func referenceRefused(cd *unstructured.Unstructured) bool {
	conds, _, _ := unstructured.NestedSlice(cd.UnstructuredContent(), "status", "conditions")
	for _, c := range conds {
		if m, ok := c.(map[string]any); ok && m["type"] == "Ready" {
			return m["status"] == "False" && m["reason"] == reasonSecretReferenceRefused
		}
	}
	return false
}

// resolvedChart is the chart a controller renders, from spec.chart or from the version's record.
type resolvedChart struct {
	url, version, repo, username string
	digest                       string // spec.chart.digest, or the digest recorded with this version's chart
	passwordRef                  map[string]string
	pullSecretRef                map[string]string
	insecureSkipVerifyTLS        bool
	source                       string // "spec.chart" or "status.managed.versionInfo[<version>].chart"
}

// chartForVersion returns the chart the controller of ownVersion renders (#461, Diego 2026-11-13):
//   - the definition's DESIRED version, versionname.ForChart(spec.chart.version): the version
//     the CRD serves for it, the same call core-provider and isVersionMigrationHandover use (#591):
//     spec.chart;
//   - any other version: the chart core-provider recorded for it in status.managed.versionInfo when
//     that version was current (helpers/status.UpdateVersionInfo writes it once and preserves it).
//     So a retiring controller keeps rendering its own chart until migration relabels the instance,
//     and never starts a new-chart upgrade it may be killed in the middle of; and an instance held on
//     an old version under upgradePolicy Manual or Paused stays on its version's chart;
//   - any other version with no recorded chart: errNoChartForVersion, never a guess.
//
// "Current" is decided from spec, never from status.apiVersion. 2.13.91 used status.apiVersion, and on
// a bump spec.chart.version moves first while core-provider writes status.apiVersion only at the end
// of its Update: on osh-052 status still said v0-3-52 for ~40s (a conflict retry included) while spec
// said 0.3.53, so the retiring v0-3-52 controller took the "current" branch, rendered 0.3.53, and was
// killed mid-upgrade (#461, recurrence on 2.13.91).
//
// Both shapes (ChartInfo and ChartInfoProps) carry the same JSON keys, read here once. The TLS flag is
// insecureSkipVerifyTLS, the API's key; the getter used to read "insecureSkipTLSverify", which the CRD
// does not have, so the flag was always false (#476).
func chartForVersion(cd *unstructured.Unstructured, ownVersion string) (resolvedChart, error) {
	specVersion, _, err := unstructured.NestedString(cd.UnstructuredContent(), "spec", "chart", "version")
	if err != nil {
		return resolvedChart{}, fmt.Errorf("resolving 'spec.chart.version': %w", err)
	}
	desired := versionname.ForChart(specVersion) // #591: the version the CRD serves
	if ownVersion == "" || ownVersion == desired {
		m, _, err := unstructured.NestedMap(cd.UnstructuredContent(), "spec", "chart")
		if err != nil {
			return resolvedChart{}, fmt.Errorf("resolving 'spec.chart': %w", err)
		}
		return readChart(m, sourceSpec)
	}
	infos, _, err := unstructured.NestedSlice(cd.UnstructuredContent(), "status", "managed", "versionInfo")
	if err != nil {
		return resolvedChart{}, fmt.Errorf("resolving 'status.managed.versionInfo': %w", err)
	}
	for _, it := range infos {
		vi, ok := it.(map[string]any)
		if !ok || vi["version"] != ownVersion {
			continue
		}
		m, ok := vi["chart"].(map[string]any)
		if !ok || m == nil {
			break
		}
		return readChart(m, "status.managed.versionInfo["+ownVersion+"].chart")
	}
	return resolvedChart{}, fmt.Errorf("%w: version %s (desired %s)", errNoChartForVersion, ownVersion, desired)
}

func readChart(m map[string]any, source string) (resolvedChart, error) {
	c := resolvedChart{source: source}
	var err error
	if c.url, _, err = unstructured.NestedString(m, "url"); err != nil {
		return c, fmt.Errorf("%s.url: %w", source, err)
	}
	if c.version, _, err = unstructured.NestedString(m, "version"); err != nil {
		return c, fmt.Errorf("%s.version: %w", source, err)
	}
	if c.digest, _, err = unstructured.NestedString(m, "digest"); err != nil {
		return c, fmt.Errorf("%s.digest: %w", source, err)
	}
	if c.repo, _, err = unstructured.NestedString(m, "repo"); err != nil {
		return c, fmt.Errorf("%s.repo: %w", source, err)
	}
	if c.username, _, err = unstructured.NestedString(m, "credentials", "username"); err != nil {
		return c, fmt.Errorf("%s.credentials.username: %w", source, err)
	}
	if c.passwordRef, _, err = unstructured.NestedStringMap(m, "credentials", "passwordRef"); err != nil {
		return c, fmt.Errorf("%s.credentials.passwordRef: %w", source, err)
	}
	if c.pullSecretRef, _, err = unstructured.NestedStringMap(m, "credentials", "pullSecretRef"); err != nil {
		return c, fmt.Errorf("%s.credentials.pullSecretRef: %w", source, err)
	}
	if c.insecureSkipVerifyTLS, _, err = unstructured.NestedBool(m, "insecureSkipVerifyTLS"); err != nil {
		return c, fmt.Errorf("%s.insecureSkipVerifyTLS: %w", source, err)
	}
	return c, nil
}

// annotationsOf returns u's annotations, as an empty (non-nil) map when it has none: nil in
// CompositionDefinitionInfo.Annotations means "the definition was not read", which a reader treats
// as unknown, so a definition with no annotations must not look unread.
func annotationsOf(u *unstructured.Unstructured) map[string]string {
	if a := u.GetAnnotations(); a != nil {
		return a
	}
	return map[string]string{}
}
