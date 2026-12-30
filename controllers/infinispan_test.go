package controllers

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	ctrl "sigs.k8s.io/controller-runtime"
)

func TestReconcileResult(t *testing.T) {
	testErr := errors.New("reconcile failure")

	tests := []struct {
		name     string
		retry    bool
		delay    time.Duration
		err      error
		expected ctrl.Result
	}{
		{
			name:     "error suppresses Requeue and RequeueAfter",
			retry:    true,
			delay:    5 * time.Second,
			err:      testErr,
			expected: ctrl.Result{},
		},
		{
			name:     "error suppresses Requeue",
			retry:    true,
			delay:    0,
			err:      testErr,
			expected: ctrl.Result{},
		},
		{
			name:     "nil error preserves Requeue and RequeueAfter",
			retry:    true,
			delay:    10 * time.Second,
			err:      nil,
			expected: ctrl.Result{Requeue: true, RequeueAfter: 10 * time.Second},
		},
		{
			name:     "nil error with no requeue returns zero result",
			retry:    false,
			delay:    0,
			err:      nil,
			expected: ctrl.Result{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := reconcileResult(tt.retry, tt.delay, tt.err)
			assert.Equal(t, tt.expected, res)
			assert.Equal(t, tt.err, err)
		})
	}
}
