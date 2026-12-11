// SPDX-License-Identifier: AGPL-3.0-only

package notfound

import (
	"errors"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func About(err error, resource schema.GroupResource, name string) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) || !apierrors.IsNotFound(err) || apierrors.IsUnexpectedServerError(err) {
		return false
	}
	details := status.Status().Details
	return details != nil && details.Group == resource.Group && details.Kind == resource.Resource && details.Name == name
}
