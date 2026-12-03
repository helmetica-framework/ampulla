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
	return now.Add(retention).UTC().Truncate(time.Second).Format(time.RFC3339)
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

// RetentionAction is what the janitor should do with a bucket now.
type RetentionAction string

const (
	RetentionIgnore RetentionAction = "Ignore"
	RetentionStart  RetentionAction = "Start"
	RetentionWait   RetentionAction = "Wait"
	RetentionDelete RetentionAction = "Delete"
)

// RetentionDecision is the janitor's next step for one bucket.
type RetentionDecision struct {
	Action   RetentionAction
	Deadline time.Time
}

// DecideRetention is the janitor's clock. It is pure: no API calls, no patches.
//
// It ignores a bucket with no label, a live claim, or a non-positive period. With a dead
// claim it starts the clock when there is no readable deadline, waits while the deadline
// is in the future, and deletes once it is due.
func DecideRetention(now time.Time, bucket *cosiv1alpha2.Bucket, claimLive bool, retention time.Duration) RetentionDecision {
	if !Retained(bucket) {
		return RetentionDecision{Action: RetentionIgnore}
	}

	if claimLive {
		return RetentionDecision{Action: RetentionIgnore}
	}

	if retention <= 0 {
		return RetentionDecision{Action: RetentionIgnore}
	}

	deadline, ok := DeleteAfter(bucket)
	if !ok {
		return RetentionDecision{Action: RetentionStart, Deadline: now.Add(retention)}
	}

	if deadline.After(now) {
		return RetentionDecision{Action: RetentionWait, Deadline: deadline}
	}

	return RetentionDecision{Action: RetentionDelete, Deadline: deadline}
}
