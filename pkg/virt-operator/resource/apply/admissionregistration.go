package apply

import (
	"context"
	"fmt"
	"reflect"

	"github.com/openshift/library-go/pkg/operator/resource/resourcemerge"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1beta1 "k8s.io/api/admissionregistration/v1beta1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	"kubevirt.io/kubevirt/pkg/controller"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
	"kubevirt.io/kubevirt/pkg/virt-operator/resource/generate/components"
)

func (r *Reconciler) createOrUpdateValidatingWebhookConfigurations(caBundle []byte, apiDeploymentsRolledOver bool) error {

	for _, webhook := range r.targetStrategy.ValidatingWebhookConfigurations() {
		err := r.createOrUpdateValidatingWebhookConfiguration(webhook, caBundle, apiDeploymentsRolledOver)
		if err != nil {
			return err
		}
	}

	return nil
}

func convertV1ValidatingWebhookToV1beta1(from *admissionregistrationv1.ValidatingWebhookConfiguration) (*admissionregistrationv1beta1.ValidatingWebhookConfiguration, error) {
	var b []byte
	b, err := from.Marshal()
	if err != nil {
		return nil, err
	}
	webhookv1beta1 := &admissionregistrationv1beta1.ValidatingWebhookConfiguration{}
	if err = webhookv1beta1.Unmarshal(b); err != nil {
		return nil, err
	}
	return webhookv1beta1, nil
}

func convertV1beta1ValidatingWebhookToV1(from *admissionregistrationv1beta1.ValidatingWebhookConfiguration) (*admissionregistrationv1.ValidatingWebhookConfiguration, error) {
	var b []byte
	b, err := from.Marshal()
	if err != nil {
		return nil, err
	}
	webhookv1 := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	if err = webhookv1.Unmarshal(b); err != nil {
		return nil, err
	}
	return webhookv1, nil
}

func convertV1MutatingWebhookToV1beta1(from *admissionregistrationv1.MutatingWebhookConfiguration) (*admissionregistrationv1beta1.MutatingWebhookConfiguration, error) {
	var b []byte
	b, err := from.Marshal()
	if err != nil {
		return nil, err
	}
	webhookv1beta1 := &admissionregistrationv1beta1.MutatingWebhookConfiguration{}
	if err = webhookv1beta1.Unmarshal(b); err != nil {
		return nil, err
	}
	return webhookv1beta1, nil
}

func convertV1beta1MutatingWebhookToV1(from *admissionregistrationv1beta1.MutatingWebhookConfiguration) (*admissionregistrationv1.MutatingWebhookConfiguration, error) {
	var b []byte
	b, err := from.Marshal()
	if err != nil {
		return nil, err
	}
	webhookv1 := &admissionregistrationv1.MutatingWebhookConfiguration{}
	if err = webhookv1.Unmarshal(b); err != nil {
		return nil, err
	}
	return webhookv1, nil
}

func (r *Reconciler) patchValidatingWebhookConfiguration(webhook *admissionregistrationv1.ValidatingWebhookConfiguration, patchBytes []byte) (patchedWebhook *admissionregistrationv1.ValidatingWebhookConfiguration, err error) {
	switch webhook.APIVersion {
	case admissionregistrationv1.SchemeGroupVersion.Version, admissionregistrationv1.SchemeGroupVersion.String():
		patchedWebhook, err = r.k8sClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Patch(context.Background(), webhook.Name, types.JSONPatchType, patchBytes, metav1.PatchOptions{})
	case admissionregistrationv1beta1.SchemeGroupVersion.Version, admissionregistrationv1beta1.SchemeGroupVersion.String():
		var out *admissionregistrationv1beta1.ValidatingWebhookConfiguration
		out, err = r.k8sClient.AdmissionregistrationV1beta1().ValidatingWebhookConfigurations().Patch(context.Background(), webhook.Name, types.JSONPatchType, patchBytes, metav1.PatchOptions{})
		if err != nil {
			return
		}
		patchedWebhook, err = convertV1beta1ValidatingWebhookToV1(out)
	default:
		err = fmt.Errorf("ValidatingWebhookConfiguration APIVersion %s not supported", webhook.APIVersion)
	}
	return
}

func (r *Reconciler) createValidatingWebhookConfiguration(webhook *admissionregistrationv1.ValidatingWebhookConfiguration) (createdWebhook *admissionregistrationv1.ValidatingWebhookConfiguration, err error) {
	switch webhook.APIVersion {
	case admissionregistrationv1.SchemeGroupVersion.Version, admissionregistrationv1.SchemeGroupVersion.String():
		createdWebhook, err = r.k8sClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Create(context.Background(), webhook, metav1.CreateOptions{})
	case admissionregistrationv1beta1.SchemeGroupVersion.Version, admissionregistrationv1beta1.SchemeGroupVersion.String():
		var webhookv1beta1 *admissionregistrationv1beta1.ValidatingWebhookConfiguration
		webhookv1beta1, err = convertV1ValidatingWebhookToV1beta1(webhook)
		if err != nil {
			return nil, err
		}
		webhookv1beta1, err = r.k8sClient.AdmissionregistrationV1beta1().ValidatingWebhookConfigurations().Create(context.Background(), webhookv1beta1, metav1.CreateOptions{})
		if err != nil {
			return nil, err
		}
		createdWebhook, err = convertV1beta1ValidatingWebhookToV1(webhookv1beta1)
	default:
		err = fmt.Errorf("ValidatingWebhookConfiguration APIVersion %s not supported", webhook.APIVersion)
	}
	return
}

func (r *Reconciler) patchMutatingWebhookConfiguration(webhook *admissionregistrationv1.MutatingWebhookConfiguration, patchBytes []byte) (patchedWebhook *admissionregistrationv1.MutatingWebhookConfiguration, err error) {
	switch webhook.APIVersion {
	case admissionregistrationv1.SchemeGroupVersion.Version, admissionregistrationv1.SchemeGroupVersion.String():
		patchedWebhook, err = r.k8sClient.AdmissionregistrationV1().MutatingWebhookConfigurations().Patch(context.Background(), webhook.Name, types.JSONPatchType, patchBytes, metav1.PatchOptions{})
	case admissionregistrationv1beta1.SchemeGroupVersion.Version, admissionregistrationv1beta1.SchemeGroupVersion.String():
		var out *admissionregistrationv1beta1.MutatingWebhookConfiguration
		out, err = r.k8sClient.AdmissionregistrationV1beta1().MutatingWebhookConfigurations().Patch(context.Background(), webhook.Name, types.JSONPatchType, patchBytes, metav1.PatchOptions{})
		if err != nil {
			return
		}
		patchedWebhook, err = convertV1beta1MutatingWebhookToV1(out)
	default:
		err = fmt.Errorf("MutatingWebhookConfiguration APIVersion %s not supported", webhook.APIVersion)
	}
	return
}

func (r *Reconciler) createMutatingWebhookConfiguration(webhook *admissionregistrationv1.MutatingWebhookConfiguration) (createdWebhook *admissionregistrationv1.MutatingWebhookConfiguration, err error) {
	switch webhook.APIVersion {
	case admissionregistrationv1.SchemeGroupVersion.Version, admissionregistrationv1.SchemeGroupVersion.String():
		createdWebhook, err = r.k8sClient.AdmissionregistrationV1().MutatingWebhookConfigurations().Create(context.Background(), webhook, metav1.CreateOptions{})
	case admissionregistrationv1beta1.SchemeGroupVersion.Version, admissionregistrationv1beta1.SchemeGroupVersion.String():
		var webhookv1beta1 *admissionregistrationv1beta1.MutatingWebhookConfiguration
		webhookv1beta1, err = convertV1MutatingWebhookToV1beta1(webhook)
		if err != nil {
			return nil, err
		}
		webhookv1beta1, err = r.k8sClient.AdmissionregistrationV1beta1().MutatingWebhookConfigurations().Create(context.Background(), webhookv1beta1, metav1.CreateOptions{})
		if err != nil {
			return nil, err
		}
		createdWebhook, err = convertV1beta1MutatingWebhookToV1(webhookv1beta1)
	default:
		err = fmt.Errorf("MutatingWebhookConfiguration APIVersion %s not supported", webhook.APIVersion)
	}
	return
}

func (r *Reconciler) createOrUpdateValidatingWebhookConfiguration(webhook *admissionregistrationv1.ValidatingWebhookConfiguration, caBundle []byte, apiDeploymentsRolledOver bool) error {
	version, imageRegistry, id := getTargetVersionRegistryID(r.kv)

	webhook = webhook.DeepCopy()

	for i := range webhook.Webhooks {
		webhook.Webhooks[i].ClientConfig.CABundle = caBundle
	}
	injectOperatorMetadata(r.kv, &webhook.ObjectMeta, version, imageRegistry, id, true)

	var cachedWebhook *admissionregistrationv1.ValidatingWebhookConfiguration
	var err error
	obj, exists, _ := r.stores.ValidationWebhookCache.Get(webhook)
	// since these objects was in the past unmanaged, reconcile and pick it up if it exists

	if !exists {
		cachedWebhook, err = r.k8sClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(context.Background(), webhook.Name, metav1.GetOptions{})
		if errors.IsNotFound(err) {
			exists = false
		} else if err != nil {
			return err
		} else {
			exists = true
		}
	} else {
		cachedWebhook = obj.(*admissionregistrationv1.ValidatingWebhookConfiguration)
	}

	certsMatch := true
	podEvictionTargetsMatch := true
	if exists {
		for _, wh := range cachedWebhook.Webhooks {
			if !reflect.DeepEqual(wh.ClientConfig.CABundle, caBundle) {
				certsMatch = false
				break
			}
		}

		// The new virt-api serves the pod eviction webhooks on a different path. Keep the
		// webhooks pointing at their current target until the new virt-api is rolled out,
		// otherwise evictions fail while the old virt-api pods are still running.
		if !apiDeploymentsRolledOver {
			keepPodEvictionWebhookTargets(webhook, cachedWebhook)
		}
		podEvictionTargetsMatch = podEvictionWebhookTargetsMatch(webhook, cachedWebhook)
	}

	if !exists {
		r.expectations.ValidationWebhook.RaiseExpectations(r.kvKey, 1, 0)
		origWebhook := webhook
		webhook, err := r.createValidatingWebhookConfiguration(webhook)
		if err != nil {
			r.expectations.ValidationWebhook.LowerExpectations(r.kvKey, 1, 0)
			log.Log.V(2).Infof("failed to create validatingwebhook %s: %+v", origWebhook.Name, origWebhook)
			return fmt.Errorf("unable to create validatingwebhook %s: %v", origWebhook.Name, err)
		}

		SetGeneration(&r.kv.Status.Generations, webhook)

		return nil
	}

	modified := new(false)
	existingCopy := cachedWebhook.DeepCopy()
	expectedGeneration := GetExpectedGeneration(webhook, r.kv.Status.Generations)

	resourcemerge.EnsureObjectMeta(modified, &existingCopy.ObjectMeta, webhook.ObjectMeta)
	// there was no change to metadata, the generation was right
	if !*modified && existingCopy.ObjectMeta.Generation == expectedGeneration && certsMatch && podEvictionTargetsMatch {
		log.Log.V(4).Infof("validatingwebhookconfiguration %v is up-to-date", webhook.GetName())
		return nil
	}

	// Patch if old version
	patchBytes, err := generateWebhooksPatch(cachedWebhook.ObjectMeta.Generation, webhook.ObjectMeta, webhook.Webhooks)
	if err != nil {
		return err
	}
	origWebhook := webhook
	webhook, err = r.patchValidatingWebhookConfiguration(webhook, patchBytes)
	if err != nil {
		log.Log.V(2).Infof("failed to update validatingwebhookconfiguration %s: %+v", origWebhook.Name, origWebhook)
		return fmt.Errorf("unable to update validatingwebhookconfiguration %s: %v", origWebhook.Name, err)
	}

	SetGeneration(&r.kv.Status.Generations, webhook)
	log.Log.V(2).Infof("validatingwebhoookconfiguration %v updated", webhook.Name)

	return nil
}

// keepPodEvictionWebhookTargets sets the target of the pod eviction webhooks in desired to
// the target they currently have in the cluster.
func keepPodEvictionWebhookTargets(desired, current *admissionregistrationv1.ValidatingWebhookConfiguration) {
	for i := range desired.Webhooks {
		wh := &desired.Webhooks[i]
		if !components.IsPodEvictionWebhook(wh.Name) {
			continue
		}
		if currentWh := findValidatingWebhook(current, wh.Name); currentWh != nil && currentWh.ClientConfig.Service != nil {
			wh.ClientConfig.Service = currentWh.ClientConfig.Service.DeepCopy()
		}
	}
}

// podEvictionWebhookTargetsMatch reports whether the pod eviction webhooks in desired and
// current point at the same service and path. The port is not compared because the API
// server defaults it.
func podEvictionWebhookTargetsMatch(desired, current *admissionregistrationv1.ValidatingWebhookConfiguration) bool {
	for _, wh := range desired.Webhooks {
		if !components.IsPodEvictionWebhook(wh.Name) {
			continue
		}
		currentWh := findValidatingWebhook(current, wh.Name)
		if currentWh == nil || !serviceTargetsMatch(wh.ClientConfig.Service, currentWh.ClientConfig.Service) {
			return false
		}
	}
	return true
}

func serviceTargetsMatch(a, b *admissionregistrationv1.ServiceReference) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Namespace == b.Namespace && a.Name == b.Name && reflect.DeepEqual(a.Path, b.Path)
}

func findValidatingWebhook(config *admissionregistrationv1.ValidatingWebhookConfiguration, name string) *admissionregistrationv1.ValidatingWebhook {
	for i := range config.Webhooks {
		if config.Webhooks[i].Name == name {
			return &config.Webhooks[i]
		}
	}
	return nil
}

func (r *Reconciler) createOrUpdateMutatingWebhookConfigurations(caBundle []byte) error {
	for _, webhook := range r.targetStrategy.MutatingWebhookConfigurations() {
		// The virt-launcher pod mutator webhook is feature-gated behind ContainerPathVolumes.
		// It's included in MutatingWebhookConfigurations() so the cleanup loop doesn't delete it,
		// but sync is handled separately by createOrDeleteContainerPathVolumesWebhook which
		// checks the feature gate and creates or deletes accordingly.
		// This mirrors how ExportProxyDeployments are handled: included in Deployments() for
		// cleanup purposes, but synced via a separate feature-gated loop.
		if webhook.Name == components.VirtLauncherPodMutatingWebhookName {
			continue
		}
		err := r.createOrUpdateMutatingWebhookConfiguration(webhook, caBundle)
		if err != nil {
			return err
		}
	}

	return nil
}

func (r *Reconciler) createOrDeleteContainerPathVolumesWebhook(caBundle []byte) error {
	webhook := components.NewVirtLauncherPodMutatingWebhookConfiguration(r.kv.Namespace)

	if r.isFeatureGateEnabled(featuregate.ContainerPathVolumesGate) {
		return r.createOrUpdateMutatingWebhookConfiguration(webhook, caBundle)
	}

	// Feature gate is disabled, delete the webhook if it exists.
	_, exists, _ := r.stores.MutatingWebhookCache.Get(webhook)
	if exists {
		if key, err := controller.KeyFunc(webhook); err == nil {
			r.expectations.MutatingWebhook.AddExpectedDeletion(r.kvKey, key)
			err := r.k8sClient.AdmissionregistrationV1().MutatingWebhookConfigurations().Delete(
				context.Background(), webhook.Name, metav1.DeleteOptions{})
			if err != nil {
				r.expectations.MutatingWebhook.DeletionObserved(r.kvKey, key)
				return fmt.Errorf("unable to delete mutatingwebhook %s: %v", webhook.Name, err)
			}
			log.Log.V(2).Infof("mutatingwebhookconfiguration %v deleted (feature gate disabled)", webhook.Name)
		}
	}

	return nil
}

func generateWebhooksPatch(generation int64, metaData metav1.ObjectMeta, webhooks any) ([]byte, error) {
	patchSet := patch.New(patch.WithTest("/metadata/generation", generation))
	patchSet.AddOption(createLabelsAndAnnotationsPatch(&metaData)...)
	patchSet.AddOption(patch.WithReplace("/webhooks", webhooks))
	return patchSet.GeneratePayload()
}

func (r *Reconciler) createOrUpdateMutatingWebhookConfiguration(webhook *admissionregistrationv1.MutatingWebhookConfiguration, caBundle []byte) error {
	version, imageRegistry, id := getTargetVersionRegistryID(r.kv)

	webhook = webhook.DeepCopy()

	for i := range webhook.Webhooks {
		webhook.Webhooks[i].ClientConfig.CABundle = caBundle
	}

	injectOperatorMetadata(r.kv, &webhook.ObjectMeta, version, imageRegistry, id, true)

	var cachedWebhook *admissionregistrationv1.MutatingWebhookConfiguration
	var err error
	obj, exists, _ := r.stores.MutatingWebhookCache.Get(webhook)
	// since these objects was in the past unmanaged, reconcile and pick it up if it exists
	if !exists {
		cachedWebhook, err = r.k8sClient.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(context.Background(), webhook.Name, metav1.GetOptions{})
		if errors.IsNotFound(err) {
			exists = false
		} else if err != nil {
			return err
		} else {
			exists = true
		}
	} else {
		cachedWebhook = obj.(*admissionregistrationv1.MutatingWebhookConfiguration)
	}

	certsMatch := true
	if exists {
		for _, wh := range cachedWebhook.Webhooks {
			if !reflect.DeepEqual(wh.ClientConfig.CABundle, caBundle) {
				certsMatch = false
				break
			}
		}
	}

	if !exists {
		r.expectations.MutatingWebhook.RaiseExpectations(r.kvKey, 1, 0)
		origWebhook := webhook
		webhook, err := r.createMutatingWebhookConfiguration(webhook)
		if err != nil {
			r.expectations.MutatingWebhook.LowerExpectations(r.kvKey, 1, 0)
			log.Log.V(2).Infof("failed to create mutatingwebhook %s: %+v", origWebhook.Name, origWebhook)
			return fmt.Errorf("unable to create mutatingwebhook %s: %v", origWebhook.Name, err)
		}

		SetGeneration(&r.kv.Status.Generations, webhook)
		log.Log.V(2).Infof("mutatingwebhoookconfiguration %v created", webhook.Name)
		return nil
	}

	modified := new(false)
	existingCopy := cachedWebhook.DeepCopy()
	expectedGeneration := GetExpectedGeneration(webhook, r.kv.Status.Generations)

	resourcemerge.EnsureObjectMeta(modified, &existingCopy.ObjectMeta, webhook.ObjectMeta)
	// there was no change to metadata, the generation was right
	if !*modified && existingCopy.ObjectMeta.Generation == expectedGeneration && certsMatch {
		log.Log.V(4).Infof("mutating webhook configuration %v is up-to-date", webhook.GetName())
		return nil
	}

	patchBytes, err := generateWebhooksPatch(cachedWebhook.ObjectMeta.Generation, webhook.ObjectMeta, webhook.Webhooks)
	if err != nil {
		return err
	}
	origWebhook := webhook
	webhook, err = r.patchMutatingWebhookConfiguration(webhook, patchBytes)
	if err != nil {
		log.Log.V(2).Infof("failed to update mutatingwebhookconfiguration %s: %+v", origWebhook.Name, origWebhook)
		return fmt.Errorf("unable to update mutatingwebhookconfiguration %s: %v", origWebhook.Name, err)
	}

	SetGeneration(&r.kv.Status.Generations, webhook)
	log.Log.V(2).Infof("mutatingwebhoookconfiguration %v updated", webhook.Name)

	return nil
}

func (r *Reconciler) createOrUpdateValidatingAdmissionPolicyBindings() error {
	if !r.config.ValidatingAdmissionPolicyBindingEnabled {
		return nil
	}

	for _, validatingAdmissionPolicyBinding := range r.targetStrategy.ValidatingAdmissionPolicyBindings() {
		err := r.createOrUpdateValidatingAdmissionPolicyBinding(validatingAdmissionPolicyBinding.DeepCopy())
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *Reconciler) createOrUpdateValidatingAdmissionPolicyBinding(validatingAdmissionPolicyBinding *admissionregistrationv1.ValidatingAdmissionPolicyBinding) error {
	admissionRegistrationV1 := r.k8sClient.AdmissionregistrationV1()
	version, imageRegistry, id := getTargetVersionRegistryID(r.kv)

	injectOperatorMetadata(r.kv, &validatingAdmissionPolicyBinding.ObjectMeta, version, imageRegistry, id, true)

	obj, exists, _ := r.stores.ValidatingAdmissionPolicyBindingCache.Get(validatingAdmissionPolicyBinding)

	if !exists {
		r.expectations.ValidatingAdmissionPolicyBinding.RaiseExpectations(r.kvKey, 1, 0)
		_, err := admissionRegistrationV1.ValidatingAdmissionPolicyBindings().Create(context.Background(), validatingAdmissionPolicyBinding, metav1.CreateOptions{})
		if err != nil {
			r.expectations.ValidatingAdmissionPolicyBinding.LowerExpectations(r.kvKey, 1, 0)
			log.Log.V(2).Infof("failed to create validatingAdmissionPolicyBinding %s: %+v", validatingAdmissionPolicyBinding.Name, validatingAdmissionPolicyBinding)
			return fmt.Errorf("unable to create validatingAdmissionPolicyBinding %s: %v", validatingAdmissionPolicyBinding.Name, err)
		}

		return nil
	}

	cachedValidatingAdmissionPolicyBinding := obj.(*admissionregistrationv1.ValidatingAdmissionPolicyBinding)

	patchSet := patch.New()
	patchSet.AddOption(getObjectMetaPatch(validatingAdmissionPolicyBinding.ObjectMeta,
		cachedValidatingAdmissionPolicyBinding.ObjectMeta)...)

	if !equality.Semantic.DeepEqual(cachedValidatingAdmissionPolicyBinding.Spec, validatingAdmissionPolicyBinding.Spec) {
		patchSet.AddOption(patch.WithReplace("/spec", validatingAdmissionPolicyBinding.Spec))
	}
	if patchSet.IsEmpty() {
		log.Log.V(4).Infof("validatingAdmissionPolicyBinding %v is up-to-date", validatingAdmissionPolicyBinding.GetName())
		return nil
	}
	p, err := patchSet.GeneratePayload()
	if err != nil {
		log.Log.V(2).Infof("failed to generate validatingAdmissionPolicyBinding patch for %s: %+v", validatingAdmissionPolicyBinding.Name, validatingAdmissionPolicyBinding)
		return fmt.Errorf("unable to generate validatingAdmissionPolicyBinding patch operations for %s: %v", validatingAdmissionPolicyBinding.Name, err)
	}

	_, err = admissionRegistrationV1.ValidatingAdmissionPolicyBindings().Patch(context.Background(),
		validatingAdmissionPolicyBinding.Name,
		types.JSONPatchType,
		p,
		metav1.PatchOptions{})
	if err != nil {
		log.Log.V(2).Infof("failed to patch validatingAdmissionPolicyBinding %s: %+v", validatingAdmissionPolicyBinding.Name, validatingAdmissionPolicyBinding)
		return fmt.Errorf("unable to patch validatingAdmissionPolicyBinding %s: %v", validatingAdmissionPolicyBinding.Name, err)
	}

	log.Log.V(2).Infof("validatingAdmissionPolicyBinding %v patched", validatingAdmissionPolicyBinding.GetName())
	return nil
}

func (r *Reconciler) createOrUpdateValidatingAdmissionPolicies() error {
	if !r.config.ValidatingAdmissionPolicyEnabled {
		return nil
	}

	for _, validatingAdmissionPolicy := range r.targetStrategy.ValidatingAdmissionPolicies() {
		err := r.createOrUpdateValidatingAdmissionPolicy(validatingAdmissionPolicy.DeepCopy())
		if err != nil {
			return err
		}
	}

	return nil
}

func (r *Reconciler) createOrUpdateValidatingAdmissionPolicy(validatingAdmissionPolicy *admissionregistrationv1.ValidatingAdmissionPolicy) error {
	admissionRegistrationV1 := r.k8sClient.AdmissionregistrationV1()
	version, imageRegistry, id := getTargetVersionRegistryID(r.kv)

	injectOperatorMetadata(r.kv, &validatingAdmissionPolicy.ObjectMeta, version, imageRegistry, id, true)

	obj, exists, _ := r.stores.ValidatingAdmissionPolicyCache.Get(validatingAdmissionPolicy)

	if !exists {
		r.expectations.ValidatingAdmissionPolicy.RaiseExpectations(r.kvKey, 1, 0)
		_, err := admissionRegistrationV1.ValidatingAdmissionPolicies().Create(context.Background(), validatingAdmissionPolicy, metav1.CreateOptions{})
		if err != nil {
			r.expectations.ValidatingAdmissionPolicy.LowerExpectations(r.kvKey, 1, 0)
			log.Log.V(2).Infof("failed to create validatingAdmissionPolicy %s: %+v", validatingAdmissionPolicy.Name, validatingAdmissionPolicy)
			return fmt.Errorf("unable to create validatingAdmissionPolicy %s: %v", validatingAdmissionPolicy.Name, err)
		}

		return nil
	}

	cachedValidatingAdmissionPolicy := obj.(*admissionregistrationv1.ValidatingAdmissionPolicy)

	patchSet := patch.New()
	patchSet.AddOption(getObjectMetaPatch(validatingAdmissionPolicy.ObjectMeta, cachedValidatingAdmissionPolicy.ObjectMeta)...)

	if !equality.Semantic.DeepEqual(cachedValidatingAdmissionPolicy.Spec, validatingAdmissionPolicy.Spec) {
		patchSet.AddOption(patch.WithReplace("/spec", validatingAdmissionPolicy.Spec))
	}
	if patchSet.IsEmpty() {
		log.Log.V(4).Infof("validatingAdmissionPolicyBinding %v is up-to-date", validatingAdmissionPolicy.GetName())
		return nil
	}
	p, err := patchSet.GeneratePayload()
	if err != nil {
		log.Log.V(2).Infof("failed to generate validatingAdmissionPolicy patch for %s: %+v", validatingAdmissionPolicy.Name, validatingAdmissionPolicy)
		return fmt.Errorf("unable to generate validatingAdmissionPolicy patch operations for %s: %v", validatingAdmissionPolicy.Name, err)
	}

	_, err = admissionRegistrationV1.ValidatingAdmissionPolicies().Patch(context.Background(), validatingAdmissionPolicy.Name, types.JSONPatchType, p, metav1.PatchOptions{})
	if err != nil {
		log.Log.V(2).Infof("failed to patch validatingAdmissionPolicy %s: %+v", validatingAdmissionPolicy.Name, validatingAdmissionPolicy)
		return fmt.Errorf("unable to patch validatingAdmissionPolicy %s: %v", validatingAdmissionPolicy.Name, err)
	}

	log.Log.V(2).Infof("validatingAdmissionPolicy %v patched", validatingAdmissionPolicy.GetName())
	return nil
}
