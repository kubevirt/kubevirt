package apply

import (
	"context"
	"fmt"
	"slices"

	"github.com/openshift/library-go/pkg/operator/resource/resourcemerge"

	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
)

func getSubresourcesForVersion(crd *extv1.CustomResourceDefinition, version string) *extv1.CustomResourceSubresources {
	for _, v := range crd.Spec.Versions {
		if version == v.Name {
			return v.Subresources
		}
	}
	return nil
}

func needsSubresourceStatusEnable(crd, cachedCrd *extv1.CustomResourceDefinition) bool {
	for _, version := range crd.Spec.Versions {
		if version.Subresources != nil && version.Subresources.Status != nil {
			subresource := getSubresourcesForVersion(cachedCrd, version.Name)
			if subresource == nil || subresource.Status == nil {
				return true
			}
		}
	}
	return false
}

func needsSubresourceStatusDisable(crdTargetVersion *extv1.CustomResourceDefinitionVersion, cachedCrd *extv1.CustomResourceDefinition) bool {
	// subresource support needs to be introduced carefully after the control plane roll-over
	// to avoid creating zombie entities which don't get processed due to ignored status updates
	cachedSubresource := getSubresourcesForVersion(cachedCrd, crdTargetVersion.Name)
	return (cachedSubresource == nil || cachedSubresource.Status == nil) &&
		(crdTargetVersion.Subresources != nil && crdTargetVersion.Subresources.Status != nil)
}

// preserveStoredCRDVersions keeps definitions Kubernetes still needs to read
// persisted objects. The API server rejects updates that omit a version listed
// in status.storedVersions. Keep missing definitions unserved and non-storage
// until migration clears their history, without changing either input.
func preserveStoredCRDVersions(crd, cachedCrd *extv1.CustomResourceDefinition) (*extv1.CustomResourceDefinition, error) {
	updated := crd
	for _, storedVersion := range cachedCrd.Status.StoredVersions {
		hasName := func(v extv1.CustomResourceDefinitionVersion) bool { return v.Name == storedVersion }
		if slices.ContainsFunc(updated.Spec.Versions, hasName) {
			continue
		}
		index := slices.IndexFunc(cachedCrd.Spec.Versions, hasName)
		if index == -1 {
			return nil, fmt.Errorf("unable to patch crd %s: %s is recorded in status.storedVersions but its definition is missing from spec.versions; restore the version definition before retrying", crd.Name, storedVersion)
		}
		if updated == crd {
			updated = crd.DeepCopy()
		}
		version := cachedCrd.Spec.Versions[index].DeepCopy()
		version.Served = false
		version.Storage = false
		updated.Spec.Versions = append(updated.Spec.Versions, *version)
	}
	return updated, nil
}

func patchCRD(client clientset.Interface, crd, cachedCrd *extv1.CustomResourceDefinition, ops []patch.PatchOption) (*extv1.CustomResourceDefinition, error) {
	name := crd.GetName()
	crd, err := preserveStoredCRDVersions(crd, cachedCrd)
	if err != nil {
		return nil, err
	}
	ops = append(ops, patch.WithReplace("/spec", crd.Spec))
	patchBytes, err := patch.New(ops...).GeneratePayload()
	if err != nil {
		return nil, err
	}
	origCrd := crd
	crd, err = client.ApiextensionsV1().CustomResourceDefinitions().Patch(context.Background(), name, types.JSONPatchType, patchBytes, metav1.PatchOptions{})
	if err != nil {
		log.Log.V(2).Infof("failed to patch crd %s: %+v", origCrd.Name, origCrd)
		return nil, fmt.Errorf("unable to patch crd %s: %v", origCrd.Name, err)
	}

	log.Log.V(2).Infof("crd %v updated", name)
	return crd, nil
}

func (r *Reconciler) createOrUpdateCrds() error {
	for _, crd := range r.targetStrategy.CRDs() {
		err := r.createOrUpdateCrd(crd)
		if err != nil {
			return err
		}
	}

	return nil
}

func (r *Reconciler) createOrUpdateCrd(crd *extv1.CustomResourceDefinition) error {
	client := r.virtClient.ExtensionsClient()
	version, imageRegistry, id := getTargetVersionRegistryID(r.kv)
	var cachedCrd *extv1.CustomResourceDefinition

	crd = crd.DeepCopy()
	injectOperatorMetadata(r.kv, &crd.ObjectMeta, version, imageRegistry, id, true)
	obj, exists, _ := r.stores.OperatorCrdCache.Get(crd)
	// since these objects was in the past unmanaged, reconcile and pick it up if it exists
	if !exists {
		var err error
		cachedCrd, err = client.ApiextensionsV1().CustomResourceDefinitions().Get(context.Background(), crd.Name, metav1.GetOptions{})
		if errors.IsNotFound(err) {
			exists = false
		} else if err != nil {
			return err
		} else {
			exists = true
		}
	}

	if !exists {
		// Create non existent
		r.expectations.OperatorCrd.RaiseExpectations(r.kvKey, 1, 0)
		createdCRD, err := client.ApiextensionsV1().CustomResourceDefinitions().Create(context.Background(), crd, metav1.CreateOptions{})
		if err != nil {
			r.expectations.OperatorCrd.LowerExpectations(r.kvKey, 1, 0)
			log.Log.V(2).Infof("failed to create crd %s: %+v", crd.Name, crd)
			return fmt.Errorf("unable to create crd %s: %v", crd.Name, err)
		}

		SetGeneration(&r.kv.Status.Generations, createdCRD)
		log.Log.V(2).Infof("crd %v created", crd.GetName())
		return nil
	}

	if cachedCrd == nil {
		cachedCrd = obj.(*extv1.CustomResourceDefinition)
	}
	modified := new(false)
	expectedGeneration := GetExpectedGeneration(crd, r.kv.Status.Generations)

	resourcemerge.EnsureObjectMeta(modified, &cachedCrd.ObjectMeta, crd.ObjectMeta)
	// there was no change to metadata, the generation was right
	if !*modified && cachedCrd.GetGeneration() == expectedGeneration {
		log.Log.V(4).Infof("crd %v is up-to-date", crd.GetName())
		return nil
	}

	// Patch if old version
	for i := range crd.Spec.Versions {
		if needsSubresourceStatusDisable(&crd.Spec.Versions[i], cachedCrd) {
			crd.Spec.Versions[i].Subresources.Status = nil
		}
	}
	// Add Labels and Annotations Patches
	crd, err := patchCRD(client, crd, cachedCrd, createLabelsAndAnnotationsPatch(&crd.ObjectMeta))
	if err != nil {
		return err
	}

	SetGeneration(&r.kv.Status.Generations, crd)

	return nil
}

func (r *Reconciler) rolloutNonCompatibleCRDChanges() error {
	for _, crd := range r.targetStrategy.CRDs() {
		err := r.rolloutNonCompatibleCRDChange(crd)
		if err != nil {
			return err
		}
	}

	return nil
}

func (r *Reconciler) rolloutNonCompatibleCRDChange(crd *extv1.CustomResourceDefinition) error {
	client := r.virtClient.ExtensionsClient()
	version, imageRegistry, id := getTargetVersionRegistryID(r.kv)
	var cachedCrd *extv1.CustomResourceDefinition

	crd = crd.DeepCopy()
	obj, exists, err := r.stores.OperatorCrdCache.Get(crd)
	if !exists {
		return err
	}

	cachedCrd = obj.(*extv1.CustomResourceDefinition)
	injectOperatorMetadata(r.kv, &crd.ObjectMeta, version, imageRegistry, id, true)
	if objectMatchesVersion(&cachedCrd.ObjectMeta, version, imageRegistry, id, r.kv.GetGeneration()) {
		// Patch if in the deployed version the subresource is not enabled
		if !needsSubresourceStatusEnable(crd, cachedCrd) {
			return nil
		}
		// enable the status subresources now, in case that they were disabled before
		if _, err := patchCRD(client, crd, cachedCrd, []patch.PatchOption{}); err != nil {
			return err
		}

		return nil
	}

	log.Log.V(4).Infof("crd %v is up-to-date", crd.GetName())
	return nil
}
