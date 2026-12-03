package controllers_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	cosiv1alpha2 "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/helmetica-framework/ampulla/internal/backup"
	"github.com/helmetica-framework/ampulla/testutil"
)

func TestRetentionManager_DeletesAfterClaimGone(t *testing.T) {
	c := setup(t, backup.Defaults{DeletionRetention: time.Second})
	ctx := t.Context()

	bucket := &cosiv1alpha2.Bucket{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "orphan",
			Labels: map[string]string{backup.RetentionLabel: "true"},
		},
		Spec: cosiv1alpha2.BucketSpec{
			DriverName:     "test.ampulla.helmetica.io",
			DeletionPolicy: cosiv1alpha2.BucketDeletionPolicyRetain,
			Protocols:      []cosiv1alpha2.ObjectProtocol{cosiv1alpha2.ObjectProtocolS3},
			BucketClaimRef: cosiv1alpha2.BucketClaimReference{
				Name:      "orders-backup",
				Namespace: "gone",
			},
		},
	}
	require.NoError(t, c.Create(ctx, bucket))

	key := client.ObjectKey{Name: "orphan"}
	require.EventuallyWithT(t, func(t *assert.CollectT) {
		current := &cosiv1alpha2.Bucket{}
		err := c.Get(ctx, key, current)
		if apierrors.IsNotFound(err) {
			return
		}
		if !assert.NoError(t, err) {
			return
		}
		assert.NotEmpty(t, current.Annotations[backup.DeleteAfterAnnotation], "the clock has started")
	}, eventually, tick)

	require.EventuallyWithT(t, func(t *assert.CollectT) {
		err := c.Get(ctx, key, &cosiv1alpha2.Bucket{})
		assert.True(t, apierrors.IsNotFound(err), "the bucket is deleted after the deadline: %v", err)
	}, eventually, tick)
}

// TestRetentionManager_StartsClockWhenLiveClaimGoesAway covers the claim that ends after
// the janitor's first look at the bucket. Nothing on the Bucket changes when the claim
// goes away, so the janitor needs the BucketClaim watch to come back and start the clock.
func TestRetentionManager_StartsClockWhenLiveClaimGoesAway(t *testing.T) {
	c := setup(t, backup.Defaults{DeletionRetention: 2 * time.Second})
	ctx := t.Context()

	ns := testutil.TmpNamespace(t, c)
	claim := &cosiv1alpha2.BucketClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "orders-backup",
			// The claim cache is filtered on this label, which ampulla writes.
			Labels: map[string]string{"ampulla.helmetica.io/managed": "orders"},
		},
		Spec: cosiv1alpha2.BucketClaimSpec{
			BucketClassName: "test-class",
			Protocols:       []cosiv1alpha2.ObjectProtocol{cosiv1alpha2.ObjectProtocolS3},
		},
	}
	require.NoError(t, c.Create(ctx, claim))

	key := client.ObjectKey{Name: "orders-retained"}
	bucket := &cosiv1alpha2.Bucket{
		ObjectMeta: metav1.ObjectMeta{
			Name:   key.Name,
			Labels: map[string]string{backup.RetentionLabel: "true"},
		},
		Spec: cosiv1alpha2.BucketSpec{
			DriverName:     "test.ampulla.helmetica.io",
			DeletionPolicy: cosiv1alpha2.BucketDeletionPolicyRetain,
			Protocols:      []cosiv1alpha2.ObjectProtocol{cosiv1alpha2.ObjectProtocolS3},
			BucketClaimRef: cosiv1alpha2.BucketClaimReference{
				Name:      claim.Name,
				Namespace: claim.Namespace,
				UID:       claim.UID,
			},
		},
	}
	require.NoError(t, c.Create(ctx, bucket))

	// The claim is live, so the janitor must not start the clock. This wait also gives the
	// first reconcile time to run while the claim still exists.
	require.Never(t, func() bool {
		current := &cosiv1alpha2.Bucket{}
		if err := c.Get(ctx, key, current); err != nil {
			return false
		}
		return current.Annotations[backup.DeleteAfterAnnotation] != ""
	}, 2*time.Second, tick)

	require.NoError(t, c.Delete(ctx, claim))

	require.EventuallyWithT(t, func(t *assert.CollectT) {
		current := &cosiv1alpha2.Bucket{}
		if !assert.NoError(t, c.Get(ctx, key, current)) {
			return
		}
		assert.NotEmpty(t, current.Annotations[backup.DeleteAfterAnnotation],
			"the clock starts when the claim goes away")
	}, eventually, tick)
}

// TestRetentionManager_StartsClockWhenClaimIsTerminating covers a claim that is stuck
// deleting. The object still exists, but it has a deletion timestamp and can never come
// back, so it must not keep the bucket alive.
func TestRetentionManager_StartsClockWhenClaimIsTerminating(t *testing.T) {
	c := setup(t, backup.Defaults{DeletionRetention: time.Hour})
	ctx := t.Context()

	ns := testutil.TmpNamespace(t, c)
	claim := &cosiv1alpha2.BucketClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  ns,
			Name:       "orders-backup",
			Labels:     map[string]string{"ampulla.helmetica.io/managed": "orders"},
			Finalizers: []string{"test.ampulla.helmetica.io/hold"},
		},
		Spec: cosiv1alpha2.BucketClaimSpec{
			BucketClassName: "test-class",
			Protocols:       []cosiv1alpha2.ObjectProtocol{cosiv1alpha2.ObjectProtocolS3},
		},
	}
	require.NoError(t, c.Create(ctx, claim))

	key := client.ObjectKey{Name: "orders-retained"}
	bucket := &cosiv1alpha2.Bucket{
		ObjectMeta: metav1.ObjectMeta{
			Name:   key.Name,
			Labels: map[string]string{backup.RetentionLabel: "true"},
		},
		Spec: cosiv1alpha2.BucketSpec{
			DriverName:     "test.ampulla.helmetica.io",
			DeletionPolicy: cosiv1alpha2.BucketDeletionPolicyRetain,
			Protocols:      []cosiv1alpha2.ObjectProtocol{cosiv1alpha2.ObjectProtocolS3},
			BucketClaimRef: cosiv1alpha2.BucketClaimReference{
				Name:      claim.Name,
				Namespace: claim.Namespace,
				UID:       claim.UID,
			},
		},
	}
	require.NoError(t, c.Create(ctx, bucket))

	// The finalizer keeps the object, so the claim is terminating but not gone.
	require.NoError(t, c.Delete(ctx, claim))

	require.EventuallyWithT(t, func(t *assert.CollectT) {
		current := &cosiv1alpha2.Bucket{}
		if !assert.NoError(t, c.Get(ctx, key, current)) {
			return
		}
		assert.NotEmpty(t, current.Annotations[backup.DeleteAfterAnnotation],
			"a terminating claim starts the clock")
	}, eventually, tick)

	terminating := &cosiv1alpha2.BucketClaim{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(claim), terminating))
	assert.False(t, terminating.DeletionTimestamp.IsZero(), "the claim is still present")
}

// TestRetentionManager_ClearsDeadlineForLiveClaim covers the stale deadline after a
// policy is recreated. The janitor owns the annotation, so SSA deletes it by omission.
func TestRetentionManager_ClearsDeadlineForLiveClaim(t *testing.T) {
	c := setup(t, testDefaults)
	ctx := t.Context()

	ns := testutil.TmpNamespace(t, c)
	claim := &cosiv1alpha2.BucketClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "orders-backup"},
		Spec: cosiv1alpha2.BucketClaimSpec{
			BucketClassName: "test-class",
			Protocols:       []cosiv1alpha2.ObjectProtocol{cosiv1alpha2.ObjectProtocolS3},
		},
	}
	require.NoError(t, c.Create(ctx, claim))

	bucket := &cosiv1alpha2.Bucket{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "orders-live",
			Labels: map[string]string{backup.RetentionLabel: "true"},
		},
		Spec: cosiv1alpha2.BucketSpec{
			DriverName:     "test.ampulla.helmetica.io",
			DeletionPolicy: cosiv1alpha2.BucketDeletionPolicyRetain,
			Protocols:      []cosiv1alpha2.ObjectProtocol{cosiv1alpha2.ObjectProtocolS3},
			BucketClaimRef: cosiv1alpha2.BucketClaimReference{
				Name:      claim.Name,
				Namespace: claim.Namespace,
				UID:       claim.UID,
			},
		},
	}
	require.NoError(t, c.Create(ctx, bucket))

	apply := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "objectstorage.k8s.io/v1alpha2",
		"kind":       "Bucket",
		"metadata": map[string]any{
			"name": bucket.Name,
			"annotations": map[string]any{
				backup.DeleteAfterAnnotation: backup.Deadline(time.Now(), time.Hour),
			},
		},
	}}
	require.NoError(t, c.Apply(ctx, client.ApplyConfigurationFromUnstructured(apply),
		client.FieldOwner("ampulla:janitor:deadline"), client.ForceOwnership))

	require.EventuallyWithT(t, func(t *assert.CollectT) {
		current := &cosiv1alpha2.Bucket{}
		if !assert.NoError(t, c.Get(ctx, client.ObjectKey{Name: bucket.Name}, current)) {
			return
		}
		assert.NotContains(t, current.Annotations, backup.DeleteAfterAnnotation)
	}, eventually, tick)

	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: bucket.Name}, &cosiv1alpha2.Bucket{}),
		"a live claim keeps the bucket")
}
