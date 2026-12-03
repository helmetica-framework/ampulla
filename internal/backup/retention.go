package backup

import (
	"time"

	cosiv1alpha2 "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
)

const (
	// RetentionLabel marks a bucket that may outlive its policy.
	RetentionLabel = "ampulla.helmetica.io/deletion-retention"
	// DeleteAfterAnnotation is when the janitor may delete the bucket.
	DeleteAfterAnnotation = "ampulla.helmetica.io/delete-after"
)

// Deadline returns now+retention as RFC3339, UTC, truncated to the second.
func Deadline(now time.Time, retention time.Duration) string {
	return now.Add(retention).UTC().Format(time.RFC3339)
}

// DeleteAfter parses the delete-after annotation. Missing or malformed is false.
func DeleteAfter(bucket *cosiv1alpha2.Bucket) (time.Time, bool) {
	afterStr := bucket.GetAnnotations()[DeleteAfterAnnotation]

	if afterStr == "" {
		return time.Time{}, false
	}

	after, err := time.Parse(time.RFC3339, afterStr)
	if err != nil {
		return time.Time{}, false
	}

	return after, true
}

// Retained reports whether the bucket carries the retention label.
func Retained(bucket *cosiv1alpha2.Bucket) bool {
	_, exists := bucket.GetLabels()[RetentionLabel]
	return exists
}
