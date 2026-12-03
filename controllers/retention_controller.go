package controllers

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	cosiv1alpha2 "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/helmetica-framework/ampulla/internal/backup"
)

const (
	policyOwner   = client.FieldOwner("ampulla:janitor:policy")
	deadlineOwner = client.FieldOwner("ampulla:janitor:deadline")
)

// +kubebuilder:rbac:groups=objectstorage.k8s.io,resources=buckets,verbs=get;list;watch;update;patch;delete

// RetentionManager deletes labelled buckets after their policy is gone.
type RetentionManager struct {
	client.Client

	// APIReader reads the BucketClaim. A cache lag could start the deletion clock early
	// or delay it, so this read must be authoritative.
	APIReader client.Reader

	Recorder events.EventRecorder
	Log      logr.Logger

	// Retention is the controller default, from --default-deletion-retention.
	Retention time.Duration
}

// Reconcile starts the clock when the claim is gone, waits for the deadline, and deletes
// the bucket when it is due. A live claim clears any stale deadline.
func (r *RetentionManager) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	bucket := &cosiv1alpha2.Bucket{}

	err := r.Get(ctx, req.NamespacedName, bucket)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("reading bucket %s: %w", req.NamespacedName, err)
	}

	if !backup.Retained(bucket) {
		r.Log.V(1).Info("bucket has no retention label", "bucket", bucket.GetName())
		return ctrl.Result{}, nil
	}

	claim := &cosiv1alpha2.BucketClaim{}
	claimLive := false
	claimTerminating := false

	// The API reader is authoritative: cache lag could start or delay the clock.
	err = r.APIReader.Get(ctx, client.ObjectKey{
		Name:      bucket.Spec.BucketClaimRef.Name,
		Namespace: bucket.Spec.BucketClaimRef.Namespace,
	}, claim)
	switch {
	case err == nil:
		// A claim with a deletion timestamp can never come back, so it must not keep the
		// bucket alive. This is the state a stuck finalizer leaves behind.
		claimTerminating = !claim.DeletionTimestamp.IsZero()
		claimLive = claim.UID == bucket.Spec.BucketClaimRef.UID && !claimTerminating
	case apierrors.IsNotFound(err):
		claimLive = false
	default:
		return ctrl.Result{}, fmt.Errorf("reading bucket claim %s/%s for bucket %s: %w",
			bucket.Spec.BucketClaimRef.Namespace, bucket.Spec.BucketClaimRef.Name, bucket.GetName(), err)
	}

	r.Log.V(1).Info("checked the bucket claim",
		"bucket", bucket.GetName(),
		"bucketClaim", bucket.Spec.BucketClaimRef.Name,
		"claimLive", claimLive,
		"claimTerminating", claimTerminating)

	// The janitor owns delete-after. With a live claim, clear a stale deadline.
	if claimLive {
		if _, ok := backup.DeleteAfter(bucket); ok {
			if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(bucketClearDeadlineFor(bucket.GetName())), deadlineOwner, client.ForceOwnership); err != nil {
				return ctrl.Result{}, fmt.Errorf("clearing the deadline on bucket %s: %w", bucket.GetName(), err)
			}
			delete(bucket.Annotations, backup.DeleteAfterAnnotation)
			r.Log.V(1).Info("cleared a stale deadline", "bucket", bucket.GetName())
		}
	}

	now := time.Now()
	decision := backup.DecideRetention(now, bucket, claimLive, r.Retention)

	r.Log.V(1).Info("decided the bucket retention",
		"bucket", bucket.GetName(),
		"action", decision.Action,
		"deadline", decision.Deadline)

	switch decision.Action {
	case backup.RetentionIgnore:
		return ctrl.Result{}, nil

	case backup.RetentionStart:
		deadline := backup.Deadline(now, r.Retention)
		if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(bucketDeadlineFor(bucket.GetName(), deadline)), deadlineOwner, client.ForceOwnership); err != nil {
			return ctrl.Result{}, fmt.Errorf("setting the deadline on bucket %s: %w", bucket.GetName(), err)
		}
		r.Log.V(1).Info("started the retention clock", "bucket", bucket.GetName(), "deadline", deadline)
		return ctrl.Result{RequeueAfter: min(r.Retention, time.Hour)}, nil

	case backup.RetentionWait:
		requeue := min(decision.Deadline.Sub(now), time.Hour)
		r.Log.V(1).Info("waiting for the retention deadline",
			"bucket", bucket.GetName(),
			"deadline", decision.Deadline,
			"requeueAfter", requeue)
		return ctrl.Result{RequeueAfter: requeue}, nil

	case backup.RetentionDelete:
		return r.delete(ctx, bucket)
	}

	return ctrl.Result{}, nil
}

// delete removes the bucket at the deadline. It leaves a bucket that is already
// terminating to COSI and the driver, and refuses to delete a backend bucket that another
// ready Bucket still uses.
func (r *RetentionManager) delete(ctx context.Context, bucket *cosiv1alpha2.Bucket) (ctrl.Result, error) {
	if !bucket.GetDeletionTimestamp().IsZero() {
		r.Log.Info("bucket is already terminating, leaving it to the driver", "bucket", bucket.GetName())
		return ctrl.Result{RequeueAfter: time.Hour}, nil
	}

	buckets := &cosiv1alpha2.BucketList{}

	// The cached client only sees labelled buckets, so no selector is needed.
	err := r.List(ctx, buckets)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("listing buckets for the shared backend check: %w", err)
	}

	// A manually reattached bucket shares its backend ID with another Bucket. Do not
	// delete it. An unprovisioned bucket has no ID, so there is nothing to compare.
	if bucket.Status.BucketID != "" {
		for _, b := range buckets.Items {
			if b.GetName() == bucket.GetName() {
				continue
			}

			if b.Status.BucketID == bucket.Status.BucketID && ptr.Deref(b.Status.ReadyToUse, false) {
				r.Log.Info("refusing to delete a bucket whose backend is shared",
					"bucket", bucket.GetName(),
					"sharedWith", b.GetName(),
					"bucketID", b.Status.BucketID)
				r.Recorder.Eventf(bucket, nil, corev1.EventTypeWarning, "BucketShared", "Retention", "backend bucket is used by another Bucket")
				return ctrl.Result{RequeueAfter: time.Hour}, nil
			}
		}
	}

	r.Log.V(1).Info("deleting bucket", "bucket", bucket.GetName(), "bucketID", bucket.Status.BucketID)

	err = r.Apply(ctx, client.ApplyConfigurationFromUnstructured(bucketPolicyFor(bucket.GetName())), policyOwner, client.ForceOwnership)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("setting the deletion policy on bucket %s: %w", bucket.GetName(), err)
	}

	err = client.IgnoreNotFound(r.Delete(ctx, bucket))
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("deleting bucket %s: %w", bucket.GetName(), err)
	}

	r.Log.Info("deleted bucket", "bucket", bucket.GetName(), "bucketID", bucket.Status.BucketID)

	return ctrl.Result{}, nil
}

// SetupWithManager wires the janitor. The Bucket cache is filtered on the retention label
// in cache.go; the controller therefore only sees buckets it is allowed to touch. The
// BucketClaim watch is what wakes it when a claim goes away: nothing on the Bucket changes
// at that moment, and a bucket with a live claim would otherwise wait for the next resync.
func (r *RetentionManager) SetupWithManager(name string, mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named(name).
		For(&cosiv1alpha2.Bucket{}).
		Watches(&cosiv1alpha2.BucketClaim{}, handler.EnqueueRequestsFromMapFunc(r.bucketsForClaim)).
		Complete(r)
}

// bucketsForClaim maps a claim change to the retained buckets that reference it. The
// Bucket cache holds only labelled buckets, so the list is already the janitor's set.
func (r *RetentionManager) bucketsForClaim(ctx context.Context, obj client.Object) []reconcile.Request {
	claim, ok := obj.(*cosiv1alpha2.BucketClaim)
	if !ok {
		return nil
	}

	buckets := &cosiv1alpha2.BucketList{}
	if err := r.List(ctx, buckets); err != nil {
		r.Log.Error(err, "listing buckets for a claim change", "bucketClaim", claim.Name)
		return nil
	}

	var requests []reconcile.Request
	for _, bucket := range buckets.Items {
		ref := bucket.Spec.BucketClaimRef
		if ref.Name == claim.Name && ref.Namespace == claim.Namespace {
			requests = append(requests, reconcile.Request{
				NamespacedName: client.ObjectKey{Name: bucket.Name},
			})
		}
	}
	return requests
}
