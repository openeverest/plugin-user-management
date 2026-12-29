package controller

import (
	"context"
	"errors"
	"net"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/openeverest/plugin-user-management/backend/internal/engine"
)

// problemMessage says in a status why something couldn't be applied. Database
// errors can quote the statement, and with it a password hash, so those only
// go to the log.
func problemMessage(ctx context.Context, err error, what string) string {
	if errors.Is(err, engine.ErrInvalid) || errors.Is(err, engine.ErrInProgress) || errors.Is(err, engine.ErrNotReady) {
		return err.Error()
	}
	log.FromContext(ctx).Error(err, "can't "+what)

	var kubeErr apierrors.APIStatus
	if errors.As(err, &kubeErr) && kubeErr.Status().Message != "" {
		return "can't " + what + ": " + kubeErr.Status().Message
	}
	var netErr net.Error
	if errors.As(err, &netErr) || errors.Is(err, context.DeadlineExceeded) {
		return "can't " + what + ": the database can't be reached"
	}
	return "can't " + what + ": unexpected error, see the plugin's logs"
}
