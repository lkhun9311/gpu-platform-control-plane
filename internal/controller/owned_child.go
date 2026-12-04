/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// syncOwnedChild creates the child at key, or updates the one owner controls, deciding ownership on the copy it writes.
//
// controllerutil.CreateOrUpdate is not used because it reads the child again after any check made beforehand,
// and its SetControllerReference matches an existing controller reference by group, kind and name, so an object
// that appeared between the two reads, unowned or controlled by a previous parent of the same name, was adopted.
//
// Here the copy that is checked is the copy that is written.
// A create refused with AlreadyExists, or an update refused on its resourceVersion, is followed by one more read,
// through reader rather than the cache that may not have caught up.
// If that read finds a child owner does not control, it is reported as a conflict.
// Otherwise the refusal is returned and the reconcile starts over, because the parent the mutation was computed from
// may be as stale as the child was, and writing it onto a newer child could revert what another controller decided.
//
// mutate sets the fields the controller manages; create tells it whether the object is new.
// The update path sends the read copy back, so a field mutate does not set (an autoscaler's replicas, Kueue's
// suspend) keeps the value that was read.
//
// mayCreate false refuses to create a missing child and returns a nil child, so the caller can requeue and
// re-run whatever decided, on an earlier read, that a create was allowed.
//
// The bool reports a child that exists and is not controlled by owner, which the caller refuses rather than adopts.
func syncOwnedChild[T client.Object](
	ctx context.Context, c client.Client, reader client.Reader, scheme *runtime.Scheme, owner client.Object,
	key types.NamespacedName, mayCreate bool, newObj func() T, mutate func(obj T, create bool),
) (T, bool, error) {
	var zero T
	obj := newObj()
	err := c.Get(ctx, key, obj)
	switch {
	case apierrors.IsNotFound(err) && !mayCreate:
		return zero, false, nil
	case apierrors.IsNotFound(err):
		fresh := newObj()
		fresh.SetName(key.Name)
		fresh.SetNamespace(key.Namespace)
		mutate(fresh, true)
		if err := controllerutil.SetControllerReference(owner, fresh, scheme); err != nil {
			return zero, false, err
		}
		if err := c.Create(ctx, fresh); err != nil {
			if apierrors.IsAlreadyExists(err) {
				// Something took the name after the read, so whose it is has to be read rather than assumed.
				return recheckOwnedChild(ctx, reader, scheme, owner, key, newObj, err)
			}
			return zero, false, err
		}
		drillCrashAfterCreate(ctx, c, owner, fresh)
		return fresh, false, nil
	case err != nil:
		return zero, false, err
	}

	if owned, err := controlledBy(obj, owner, scheme); err != nil || !owned {
		return obj, !owned, err
	}
	before := obj.DeepCopyObject()
	mutate(obj, false)
	if equality.Semantic.DeepEqual(before, obj) {
		return obj, false, nil
	}
	// The update carries the resourceVersion of the copy checked above, so a child replaced since is refused here.
	if err := c.Update(ctx, obj); err != nil {
		if apierrors.IsConflict(err) {
			return recheckOwnedChild(ctx, reader, scheme, owner, key, newObj, err)
		}
		return zero, false, err
	}
	return obj, false, nil
}

// recheckOwnedChild reads the child again after a refused write and reports a foreign one as a conflict.
//
// An owned or missing child returns the refusal itself, so the caller's reconcile retries from a fresh parent.
func recheckOwnedChild[T client.Object](
	ctx context.Context, reader client.Reader, scheme *runtime.Scheme, owner client.Object, key types.NamespacedName,
	newObj func() T, refused error,
) (T, bool, error) {
	var zero T
	obj := newObj()
	switch err := reader.Get(ctx, key, obj); {
	case apierrors.IsNotFound(err):
		return zero, false, fmt.Errorf("%s changed under the write: %w", key, refused)
	case err != nil:
		return zero, false, err
	}
	if owned, err := controlledBy(obj, owner, scheme); err != nil || !owned {
		return obj, !owned, err
	}
	return zero, false, fmt.Errorf("%s changed under the write: %w", key, refused)
}

// deleteOwnedChild deletes the child at key only if owner controls it, and only the copy that was checked.
//
// The delete carries that copy's UID and resourceVersion as preconditions.
// The UID refuses a different object that took the name, and the resourceVersion refuses the same object
// whose owner references changed since the read.
//
// It reports whether it deleted anything; a missing or foreign child is no error and nothing to do.
// A refused delete is returned as the Conflict it is, so the caller keeps its finalizer and the next reconcile reads again.
func deleteOwnedChild(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, key types.NamespacedName, obj client.Object) (bool, error) {
	switch err := c.Get(ctx, key, obj); {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, err
	}
	if owned, err := controlledBy(obj, owner, scheme); err != nil || !owned {
		return false, err
	}
	uid, rv := obj.GetUID(), obj.GetResourceVersion()
	switch err := c.Delete(ctx, obj, client.Preconditions{UID: &uid, ResourceVersion: &rv}); {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("delete %s: %w", key, err)
	}
	return true, nil
}

// controlledBy reports whether owner is obj's controller, by UID and by group, kind and name.
//
// metav1.IsControlledBy compares the UID alone, and SetControllerReference compares group, kind and name alone.
// A reference that matches one and not the other is not this owner's, and it is refused rather than written through.
func controlledBy(obj, owner client.Object, scheme *runtime.Scheme) (bool, error) {
	ref := metav1.GetControllerOf(obj)
	if ref == nil || ref.UID != owner.GetUID() {
		return false, nil
	}
	gvk, err := apiutil.GVKForObject(owner, scheme)
	if err != nil {
		return false, err
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	if err != nil {
		// A reference whose apiVersion does not parse names nothing this owner is.
		return false, nil //nolint:nilerr // an unparseable reference is a foreign one, not a failure to read
	}
	return gv.Group == gvk.Group && ref.Kind == gvk.Kind && ref.Name == owner.GetName(), nil
}
