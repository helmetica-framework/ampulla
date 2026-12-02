package backup

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	cosiv1alpha2 "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
)

func bucketWithAnnotations(annotations map[string]string) *cosiv1alpha2.Bucket {
	return &cosiv1alpha2.Bucket{
		ObjectMeta: metav1.ObjectMeta{Annotations: annotations},
	}
}

func TestDeadline(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 500, time.UTC)

	assert.Equal(t, "2026-12-09T12:00:00Z", Deadline(now, 7*24*time.Hour))
}

func TestDeleteAfter(t *testing.T) {
	tests := []struct {
		name   string
		bucket *cosiv1alpha2.Bucket
		want   time.Time
		wantOK bool
	}{
		{
			name:   "missing annotation",
			bucket: bucketWithAnnotations(nil),
		},
		{
			name:   "malformed annotation",
			bucket: bucketWithAnnotations(map[string]string{DeleteAfterAnnotation: "soon"}),
		},
		{
			name:   "valid annotation",
			bucket: bucketWithAnnotations(map[string]string{DeleteAfterAnnotation: "2026-12-09T12:00:00Z"}),
			want:   time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC),
			wantOK: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := DeleteAfter(tt.bucket)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRetained(t *testing.T) {
	labelled := &cosiv1alpha2.Bucket{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{RetentionLabel: "true"},
		},
	}

	assert.True(t, Retained(labelled), "the label is the opt-in")
	assert.False(t, Retained(&cosiv1alpha2.Bucket{}), "anything without the label is left alone")
}
