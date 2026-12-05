package rbacgrant

import (
	"context"
	"errors"
	"fmt"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// HeartbeatInterval is how often a write-mode granter renews the Lease. The reader (the cdc's wait
// path, PR 4) treats a renewTime older than its own timeout as "granter not running".
const HeartbeatInterval = 15 * time.Second

// ErrNotWriteMode is NewHeartbeat refusing a mode that does not write.
var ErrNotWriteMode = errors.New("the rbac granter heartbeat is published only in a write mode")

// LeaseWriter is the one write the heartbeat makes.
type LeaseWriter interface {
	Renew(ctx context.Context, key types.NamespacedName, holder string, now time.Time) error
}

// Heartbeat renews the coordination Lease named by HeartbeatLeaseName.
//
// SHADOW MUST NOT PUBLISH IT. A fresh Lease is what a cdc reads as "the granter is alive and will
// grant", so a shadow granter that renewed it would tell a cdc to wait for a marker that nothing
// writes. The guarantee is structural and has three layers:
//
//  1. NewHeartbeat returns ErrNotWriteMode, and no Heartbeat, unless mode.Writes(); Mode.Writes is an
//     allow-list (only the write mode), so a new mode is read-only until it is named there.
//  2. The Runnable is built ONLY by HeartbeatFor, which the setup calls and which returns nil for a
//     mode that does not write, so there is no Lease writer in the process in shadow mode.
//  3. The reader reads only this one name, and no reader exists yet (the cdc's wait path is PR 4).
//
// A Lease RBAC grant is not a layer: core-provider's ClusterRole already holds create/update on Leases
// when leader election is on, so the RBAC cannot be said to stop it.
type Heartbeat struct {
	writer LeaseWriter
	key    types.NamespacedName
	holder string
	every  time.Duration
	now    func() time.Time
}

// NewHeartbeat builds the heartbeat for a write mode and refuses any other.
func NewHeartbeat(mode Mode, w LeaseWriter, namespace, holder string) (*Heartbeat, error) {
	if !mode.Writes() {
		return nil, fmt.Errorf("%w (mode %q)", ErrNotWriteMode, mode)
	}
	if w == nil || namespace == "" {
		return nil, errors.New("the rbac granter heartbeat needs a Lease writer and core-provider's namespace")
	}
	return &Heartbeat{writer: w, key: types.NamespacedName{Namespace: namespace, Name: HeartbeatLeaseName},
		holder: holder, every: HeartbeatInterval, now: time.Now}, nil
}

// HeartbeatFor is the setup's single entry: nil (and no error) for a mode that does not write.
func HeartbeatFor(mode Mode, w LeaseWriter, namespace, holder string) (*Heartbeat, error) {
	if !mode.Writes() {
		return nil, nil
	}
	return NewHeartbeat(mode, w, namespace, holder)
}

// Start renews once and then every interval until ctx ends (a manager Runnable).
func (h *Heartbeat) Start(ctx context.Context) error {
	t := time.NewTicker(h.every)
	defer t.Stop()
	for {
		// A failed renewal is not fatal: the Lease goes stale, which is exactly what it reports.
		_ = h.writer.Renew(ctx, h.key, h.holder, h.now())
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// KubeLeaseWriter renews the Lease through a controller-runtime client.
type KubeLeaseWriter struct{ Client client.Client }

var _ LeaseWriter = KubeLeaseWriter{}

func (w KubeLeaseWriter) Renew(ctx context.Context, key types.NamespacedName, holder string, now time.Time) error {
	var l coordinationv1.Lease
	err := w.Client.Get(ctx, key, &l)
	mt := metav1.NewMicroTime(now)
	if apierrors.IsNotFound(err) {
		return w.Client.Create(ctx, &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
			Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder, RenewTime: &mt,
				LeaseDurationSeconds: ptr.To(int32(3 * HeartbeatInterval / time.Second))},
		})
	}
	if err != nil {
		return err
	}
	l.Spec.HolderIdentity, l.Spec.RenewTime = &holder, &mt
	return w.Client.Update(ctx, &l)
}
