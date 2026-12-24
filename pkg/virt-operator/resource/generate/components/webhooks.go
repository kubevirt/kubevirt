package components

import (
	"fmt"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	clonebase "kubevirt.io/api/clone"
	clone "kubevirt.io/api/clone/v1beta1"

	"kubevirt.io/api/plugin"
	pluginv1alpha1 "kubevirt.io/api/plugin/v1alpha1"

	"kubevirt.io/api/instancetype"

	"kubevirt.io/api/core"
	"kubevirt.io/api/migrations"

	migrationsv1 "kubevirt.io/api/migrations/v1alpha1"

	backupv1 "kubevirt.io/api/backup/v1beta1"
	virtv1 "kubevirt.io/api/core/v1"
	exportv1 "kubevirt.io/api/export/v1"
	instancetypev1beta1 "kubevirt.io/api/instancetype/v1beta1"
	poolv1 "kubevirt.io/api/pool/v1beta1"
	snapshotv1 "kubevirt.io/api/snapshot/v1beta1"
)

var sideEffectNone = admissionregistrationv1.SideEffectClassNone
var sideEffectNoneOnDryRun = admissionregistrationv1.SideEffectClassNoneOnDryRun

const certificatesSecretAnnotationKey = "certificates.kubevirt.io/secret"

var defaultTimeoutSeconds = int32(10)

func NewOperatorWebhookService(operatorNamespace string) *corev1.Service {
	return &corev1.Service{
		APIVersion: "v1",
		Kind:       "Service",
		Namespace:  operatorNamespace,
		Name:       KubevirtOperatorWebhookServiceName,
		Labels: map[string]string{
			virtv1.AppLabel:          "",
			"prometheus.kubevirt.io": prometheusLabelValue,
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{
				"kubevirt.io": "virt-operator",
			},
			Ports: []corev1.ServicePort{
				{
					Name: "webhooks",
					Port: 443,
					TargetPort: intstr.IntOrString{
						Type:   intstr.String,
						StrVal: "webhooks",
					},
					Protocol: corev1.ProtocolTCP,
				},
			},
			Type: corev1.ServiceTypeClusterIP,
		},
	}
}

func NewOpertorValidatingWebhookConfiguration(operatorNamespace string) *admissionregistrationv1.ValidatingWebhookConfiguration {
	failurePolicy := admissionregistrationv1.Fail
	path := "/kubevirt-validate-delete"
	kubevirtUpdatePath := KubeVirtUpdateValidatePath

	return &admissionregistrationv1.ValidatingWebhookConfiguration{
		APIVersion: admissionregistrationv1.SchemeGroupVersion.String(),
		Kind:       "ValidatingWebhookConfiguration",
		Name:       KubeVirtOperatorValidatingWebhookName,
		Labels: map[string]string{
			virtv1.AppLabel: KubeVirtOperatorValidatingWebhookName,
		},
		Annotations: map[string]string{
			certificatesSecretAnnotationKey: "kubevirt-operator-certs",
		},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{
			{
				Name:                    "kubevirt-validator.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: operatorNamespace,
						Name:      VirtOperatorServiceName,
						Path:      &path,
					},
				},
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Delete,
					},
					APIGroups:   []string{core.GroupName},
					APIVersions: virtv1.ApiSupportedWebhookVersions,
					Resources:   []string{"kubevirts"},
				}},
				FailurePolicy:  &failurePolicy,
				TimeoutSeconds: &defaultTimeoutSeconds,
				SideEffects:    &sideEffectNone,
			},
			{
				Name:                    "kubevirt-update-validator.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Update,
					},
					APIGroups:   []string{core.GroupName},
					APIVersions: virtv1.ApiSupportedWebhookVersions,
					Resources:   []string{"kubevirts"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: operatorNamespace,
						Name:      VirtOperatorServiceName,
						Path:      &kubevirtUpdatePath,
					},
				},
			},
			{
				Name:                    "kubevirt-create-validator.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
					},
					APIGroups:   []string{core.GroupName},
					APIVersions: virtv1.ApiSupportedWebhookVersions,
					Resources:   []string{"kubevirts"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: operatorNamespace,
						Name:      VirtOperatorServiceName,
						Path:      new(KubeVirtCreateValidatePath),
					},
				},
			},
		},
	}
}

func NewVirtAPIMutatingWebhookConfiguration(installNamespace string) *admissionregistrationv1.MutatingWebhookConfiguration {
	vmPath := VMMutatePath
	vmiPath := VMIMutatePath
	migrationPath := MigrationMutatePath
	failurePolicy := admissionregistrationv1.Fail

	return &admissionregistrationv1.MutatingWebhookConfiguration{
		APIVersion: admissionregistrationv1.SchemeGroupVersion.String(),
		Kind:       "MutatingWebhookConfiguration",
		Name:       VirtAPIMutatingWebhookName,
		Labels: map[string]string{
			virtv1.AppLabel:       VirtAPIMutatingWebhookName,
			virtv1.ManagedByLabel: virtv1.ManagedByLabelOperatorValue,
		},
		Annotations: map[string]string{
			certificatesSecretAnnotationKey: VirtApiCertSecretName,
		},
		Webhooks: []admissionregistrationv1.MutatingWebhook{
			{
				Name:                    "virtualmachines-mutator.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				SideEffects:             &sideEffectNone,
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups:   []string{core.GroupName},
					APIVersions: virtv1.ApiSupportedWebhookVersions,
					Resources:   []string{"virtualmachines"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &vmPath,
					},
				},
			},
			{
				Name:                    "virtualmachineinstances-mutator.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				SideEffects:             &sideEffectNone,
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups:   []string{core.GroupName},
					APIVersions: virtv1.ApiSupportedWebhookVersions,
					Resources:   []string{"virtualmachineinstances"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &vmiPath,
					},
				},
			},
			{
				Name:                    "migrations-mutator.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				SideEffects:             &sideEffectNone,
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
					},
					APIGroups:   []string{core.GroupName},
					APIVersions: virtv1.ApiSupportedWebhookVersions,
					Resources:   []string{"virtualmachineinstancemigrations"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &migrationPath,
					},
				},
			},
			{
				Name:                    fmt.Sprintf("%s-mutator.kubevirt.io", clonebase.ResourceVMClonePlural),
				AdmissionReviewVersions: []string{"v1"},
				SideEffects:             &sideEffectNone,
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
					},
					APIGroups:   []string{clonebase.GroupName},
					APIVersions: clonebase.ApiSupportedWebhookVersions,
					Resources:   []string{clonebase.ResourceVMClonePlural},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      new(VMCloneCreateMutatePath),
					},
				},
			},
		},
	}

}

func NewVirtAPIValidatingWebhookConfiguration(installNamespace string) *admissionregistrationv1.ValidatingWebhookConfiguration {
	vmiPathCreate := VMICreateValidatePath
	vmiPathUpdate := VMIUpdateValidatePath
	vmPath := VMValidatePath
	vmirsPath := VMIRSValidatePath
	vmpoolPath := VMPoolValidatePath
	vmipresetPath := VMIPresetValidatePath
	migrationCreatePath := MigrationCreateValidatePath
	migrationUpdatePath := MigrationUpdateValidatePath
	vmSnapshotValidatePath := VMSnapshotValidatePath
	vmRestoreValidatePath := VMRestoreValidatePath
	vmBackupValidatePath := VMBackupValidatePath
	vmBackupTrackerValidatePath := VMBackupTrackerValidatePath
	vmExportValidatePath := VMExportValidatePath
	VmInstancetypeValidatePath := VMInstancetypeValidatePath
	VmClusterInstancetypeValidatePath := VMClusterInstancetypeValidatePath
	vmPreferenceValidatePath := VMPreferenceValidatePath
	vmClusterPreferenceValidatePath := VMClusterPreferenceValidatePath
	podEvictionValidatePath := PodEvictionValidatePath
	statusValidatePath := StatusValidatePath
	migrationPolicyCreateValidatePath := MigrationPolicyCreateValidatePath
	vmCloneCreateValidatePath := VMCloneCreateValidatePath
	pluginValidatePath := PluginValidatePath
	failurePolicy := admissionregistrationv1.Fail

	return &admissionregistrationv1.ValidatingWebhookConfiguration{
		APIVersion: admissionregistrationv1.SchemeGroupVersion.String(),
		Kind:       "ValidatingWebhookConfiguration",
		Name:       VirtAPIValidatingWebhookName,
		Labels: map[string]string{
			virtv1.AppLabel:       VirtAPIValidatingWebhookName,
			virtv1.ManagedByLabel: virtv1.ManagedByLabelOperatorValue,
		},
		Annotations: map[string]string{
			certificatesSecretAnnotationKey: VirtApiCertSecretName,
		},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{
			{
				Name:                    VirtLauncherEvictionInterceptorWebhookName,
				AdmissionReviewVersions: []string{"v1"},
				// We don't want to block evictions in the cluster in a case where this webhook is down.
				// The eviction of virt-launcher will still be protected by our pdb.
				FailurePolicy:  &failurePolicy,
				TimeoutSeconds: &defaultTimeoutSeconds,
				SideEffects:    &sideEffectNoneOnDryRun,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.OperationAll,
					},
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"pods/eviction"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: KubernetesServiceNamespace,
						Name:      KubernetesServiceName,
						Path:      &podEvictionValidatePath,
					},
				},
				MatchConditions: []admissionregistrationv1.MatchCondition{
					{
						Name:       "only-vms",
						Expression: `object.metadata.name.startsWith("virt-launcher")`,
					},
				},
			},
			{
				Name:                    HotplugPodEvictionInterceptorWebhookName,
				AdmissionReviewVersions: []string{"v1", "v1beta1"},
				// We don't want to block evictions in the cluster in a case where this webhook is down.
				FailurePolicy:  &failurePolicy,
				TimeoutSeconds: &defaultTimeoutSeconds,
				SideEffects:    &sideEffectNoneOnDryRun,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.OperationAll,
					},
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"pods/eviction"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: KubernetesServiceNamespace,
						Name:      KubernetesServiceName,
						Path:      &podEvictionValidatePath,
					},
				},
				MatchConditions: []admissionregistrationv1.MatchCondition{
					{
						Name:       "only-hotplug-pods",
						Expression: `object.metadata.name.startsWith("hp-volume-")`,
					},
				},
			},
			{
				Name:                    "virtualmachineinstances-create-validator.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
					},
					APIGroups:   []string{core.GroupName},
					APIVersions: virtv1.ApiSupportedWebhookVersions,
					Resources:   []string{"virtualmachineinstances"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &vmiPathCreate,
					},
				},
			},
			{
				Name:                    "virtualmachineinstances-update-validator.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Update,
					},
					APIGroups:   []string{core.GroupName},
					APIVersions: virtv1.ApiSupportedWebhookVersions,
					Resources:   []string{"virtualmachineinstances"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &vmiPathUpdate,
					},
				},
			},
			{
				Name:                    "virtualmachine-validator.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups:   []string{core.GroupName},
					APIVersions: virtv1.ApiSupportedWebhookVersions,
					Resources:   []string{"virtualmachines"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &vmPath,
					},
				},
			},
			{
				Name:                    "virtualmachinereplicaset-validator.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups:   []string{core.GroupName},
					APIVersions: virtv1.ApiSupportedWebhookVersions,
					Resources:   []string{"virtualmachineinstancereplicasets"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &vmirsPath,
					},
				},
			},
			{
				Name:                    "virtualmachinepool-validator.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups:   []string{poolv1.SchemeGroupVersion.Group},
					APIVersions: []string{poolv1.SchemeGroupVersion.Version},
					Resources:   []string{"virtualmachinepools"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &vmpoolPath,
					},
				},
			},
			{
				Name:                    "virtualmachinepreset-validator.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups:   []string{core.GroupName},
					APIVersions: virtv1.ApiSupportedWebhookVersions,
					Resources:   []string{"virtualmachineinstancepresets"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &vmipresetPath,
					},
				},
			},
			{
				Name:                    "migration-create-validator.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
					},
					APIGroups:   []string{core.GroupName},
					APIVersions: virtv1.ApiSupportedWebhookVersions,
					Resources:   []string{"virtualmachineinstancemigrations"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &migrationCreatePath,
					},
				},
			},
			{
				Name:                    "migration-update-validator.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Update,
					},
					APIGroups:   []string{core.GroupName},
					APIVersions: virtv1.ApiSupportedWebhookVersions,
					Resources:   []string{"virtualmachineinstancemigrations"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &migrationUpdatePath,
					},
				},
			},
			{
				Name:                    "virtualmachinesnapshot-validator.snapshot.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups:   []string{snapshotv1.SchemeGroupVersion.Group},
					APIVersions: []string{snapshotv1.SchemeGroupVersion.Version},
					Resources:   []string{"virtualmachinesnapshots"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &vmSnapshotValidatePath,
					},
				},
			},
			{
				Name:                    "virtualmachinerestore-validator.snapshot.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				SideEffects:             &sideEffectNone,
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups:   []string{snapshotv1.SchemeGroupVersion.Group},
					APIVersions: []string{snapshotv1.SchemeGroupVersion.Version},
					Resources:   []string{"virtualmachinerestores"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &vmRestoreValidatePath,
					},
				},
			},
			{
				Name:                    "virtualmachinebackup-validator.backup.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups:   []string{backupv1.SchemeGroupVersion.Group},
					APIVersions: []string{backupv1.SchemeGroupVersion.Version},
					Resources:   []string{"virtualmachinebackups"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &vmBackupValidatePath,
					},
				},
			},
			{
				Name:                    "virtualmachinebackuptracker-validator.backup.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups:   []string{backupv1.SchemeGroupVersion.Group},
					APIVersions: []string{backupv1.SchemeGroupVersion.Version},
					Resources:   []string{"virtualmachinebackuptrackers"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &vmBackupTrackerValidatePath,
					},
				},
			},
			{
				Name:                    "virtualmachineexport-validator.export.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups:   []string{exportv1.SchemeGroupVersion.Group},
					APIVersions: []string{exportv1.SchemeGroupVersion.Version},
					Resources:   []string{"virtualmachineexports"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &vmExportValidatePath,
					},
				},
			},
			{
				Name:                    "virtualmachineinstancetype-validator.instancetype.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups: []string{instancetypev1beta1.SchemeGroupVersion.Group},
					APIVersions: []string{
						instancetypev1beta1.SchemeGroupVersion.Version,
					},
					Resources: []string{instancetype.PluralResourceName},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &VmInstancetypeValidatePath,
					},
				},
			},
			{
				Name:                    "virtualmachineclusterinstancetype-validator.instancetype.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups: []string{instancetypev1beta1.SchemeGroupVersion.Group},
					APIVersions: []string{
						instancetypev1beta1.SchemeGroupVersion.Version,
					},
					Resources: []string{instancetype.ClusterPluralResourceName},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &VmClusterInstancetypeValidatePath,
					},
				},
			},
			{
				Name:                    "virtualmachinepreference-validator.instancetype.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups: []string{instancetypev1beta1.SchemeGroupVersion.Group},
					APIVersions: []string{
						instancetypev1beta1.SchemeGroupVersion.Version,
					},
					Resources: []string{instancetype.PluralPreferenceResourceName},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &vmPreferenceValidatePath,
					},
				},
			},
			{
				Name:                    "virtualmachineclusterpreference-validator.instancetype.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups: []string{instancetypev1beta1.SchemeGroupVersion.Group},
					APIVersions: []string{
						instancetypev1beta1.SchemeGroupVersion.Version,
					},
					Resources: []string{instancetype.ClusterPluralPreferenceResourceName},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &vmClusterPreferenceValidatePath,
					},
				},
			},
			{
				Name:                    "kubevirt-crd-status-validator.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups:   []string{core.GroupName},
					APIVersions: virtv1.ApiSupportedWebhookVersions,
					Resources: []string{
						"virtualmachines/status",
						"virtualmachineinstancereplicasets/status",
						"virtualmachineinstancemigrations/status",
					},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &statusValidatePath,
					},
				},
			},
			{
				Name:                    "migration-policy-validator.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups:   []string{migrationsv1.SchemeGroupVersion.Group},
					APIVersions: []string{migrationsv1.SchemeGroupVersion.Version},
					Resources:   []string{migrations.ResourceMigrationPolicies},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &migrationPolicyCreateValidatePath,
					},
				},
			},
			{
				Name:                    "vm-clone-validator.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups:   []string{clone.SchemeGroupVersion.Group},
					APIVersions: []string{clone.SchemeGroupVersion.Version},
					Resources:   []string{clonebase.ResourceVMClonePlural},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &vmCloneCreateValidatePath,
					},
				},
			},
			{
				Name:                    "plugin-validator.plugin.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				FailurePolicy:           &failurePolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				SideEffects:             &sideEffectNone,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
					},
					APIGroups:   []string{pluginv1alpha1.SchemeGroupVersion.Group},
					APIVersions: plugin.ApiSupportedWebhookVersions,
					Resources:   []string{plugin.ResourcePluginPlural},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &pluginValidatePath,
					},
				},
			},
		},
	}
}

const KubeVirtUpdateValidatePath = "/kubevirt-validate-update"

const KubeVirtCreateValidatePath = "/kubevirt-validate-create"

const VMICreateValidatePath = "/virtualmachineinstances-validate-create"

const VMIUpdateValidatePath = "/virtualmachineinstances-validate-update"

const VMValidatePath = "/virtualmachines-validate"

const VMIRSValidatePath = "/virtualmachinereplicaset-validate"

const VMPoolValidatePath = "/virtualmachinepool-validate"

const VMIPresetValidatePath = "/vmipreset-validate"

const MigrationCreateValidatePath = "/migration-validate-create"

const MigrationUpdateValidatePath = "/migration-validate-update"

const VMMutatePath = "/virtualmachines-mutate"

const VMIMutatePath = "/virtualmachineinstances-mutate"

const MigrationMutatePath = "/migration-mutate-create"

const VirtApiServiceName = "virt-api"

const VirtControllerServiceName = "virt-controller"

const VirtHandlerServiceName = "virt-handler"

const VirtExportProxyServiceName = "virt-exportproxy"

const VirtSynchronizationControllerServiceName = "virt-synchronization-controller"

const VirtTemplateApiServiceName = "virt-template-api-service"

const VirtTemplateWebhookServiceName = "virt-template-webhook-service"

const VirtTemplateControllerMetricsServiceName = "virt-template-controller-manager-metrics-service"

const VirtAPIValidatingWebhookName = "virt-api-validator"

const VirtOperatorServiceName = "kubevirt-operator-webhook"

const VirtAPIMutatingWebhookName = "virt-api-mutator"

const KubevirtOperatorWebhookServiceName = "kubevirt-operator-webhook"

const KubeVirtOperatorValidatingWebhookName = "virt-operator-validator"

const VMSnapshotValidatePath = "/virtualmachinesnapshots-validate"

const VMRestoreValidatePath = "/virtualmachinerestores-validate"

const VMBackupValidatePath = "/virtualmachinebackups-validate"

const VMBackupTrackerValidatePath = "/virtualmachinebackuptrackers-validate"

const VMExportValidatePath = "/virtualmachineexports-validate"

const VMInstancetypeValidatePath = "/virtualmachineinstancetypes-validate"

const VMClusterInstancetypeValidatePath = "/virtualmachineclusterinstancetypes-validate"

const VMPreferenceValidatePath = "/virtualmachinepreferences-validate"

const VMClusterPreferenceValidatePath = "/virtualmachineclusterpreferences-validate"

const StatusValidatePath = "/status-validate"

// PodEvictionValidateResource is a virtual, cluster-scoped resource served by
// virt-api on the subresources.kubevirt.io aggregated API. It handles the
// AdmissionReviews for pod evictions.
const PodEvictionValidateResource = "pod-eviction-validate"

// PodEvictionValidatePath is the aggregated API path of PodEvictionValidateResource.
//
// The pod eviction webhooks have side effects (they trigger live migrations), so
// they must only be reachable by kube-apiserver. Instead of pointing the webhooks
// directly at the virt-api service, which accepts connections without a client
// certificate, they point at the kubernetes.default service. kube-apiserver calls
// such webhooks with its loopback (system:apiserver) identity and proxies the
// request through the aggregation layer, so virt-api receives it with the
// front-proxy client certificate and authorizes it like any other subresource.
const PodEvictionValidatePath = "/apis/" + virtv1.SubresourceGroupName + "/v1/" + PodEvictionValidateResource

// LegacyPodEvictionValidatePath is the path the pod eviction webhooks used before they
// were moved to PodEvictionValidatePath. virt-api keeps serving it only while a KubeVirt
// deployment is in progress, so that evictions keep working during an upgrade from a
// version that still points the webhooks at it.
const LegacyPodEvictionValidatePath = "/pod-eviction-validate"

// Names of the webhooks that intercept pod evictions.
const (
	VirtLauncherEvictionInterceptorWebhookName = "virt-launcher-eviction-interceptor.kubevirt.io"
	HotplugPodEvictionInterceptorWebhookName   = "hotplug-pod-eviction-interceptor.kubevirt.io"
)

// IsPodEvictionWebhook returns true for the webhooks that intercept pod evictions.
func IsPodEvictionWebhook(name string) bool {
	return name == VirtLauncherEvictionInterceptorWebhookName || name == HotplugPodEvictionInterceptorWebhookName
}

// KubernetesServiceName and KubernetesServiceNamespace identify the kube-apiserver service.
const (
	KubernetesServiceName      = "kubernetes"
	KubernetesServiceNamespace = "default"
)

const MigrationPolicyCreateValidatePath = "/migration-policy-validate-create"

const VMCloneCreateValidatePath = "/vm-clone-validate-create"

const PluginValidatePath = "/plugin-validate"

const VMCloneCreateMutatePath = "/vm-clone-mutate-create"

const VirtLauncherPodMutatePath = "/virt-launcher-pod-mutate"

const VirtLauncherPodMutatingWebhookName = "virt-launcher-pod-mutator"

func NewVirtLauncherPodMutatingWebhookConfiguration(installNamespace string) *admissionregistrationv1.MutatingWebhookConfiguration {
	path := VirtLauncherPodMutatePath
	// Use Ignore so we don't block pod creation if virt-api is unavailable
	failurePolicy := admissionregistrationv1.Ignore
	// Reinvoke if other mutators make changes, ensuring we run after external mutators
	reinvocationPolicy := admissionregistrationv1.IfNeededReinvocationPolicy

	return &admissionregistrationv1.MutatingWebhookConfiguration{
		APIVersion: admissionregistrationv1.SchemeGroupVersion.String(),
		Kind:       "MutatingWebhookConfiguration",
		Name:       VirtLauncherPodMutatingWebhookName,
		Labels: map[string]string{
			virtv1.AppLabel:       VirtLauncherPodMutatingWebhookName,
			virtv1.ManagedByLabel: virtv1.ManagedByLabelOperatorValue,
		},
		Annotations: map[string]string{
			certificatesSecretAnnotationKey: VirtApiCertSecretName,
		},
		Webhooks: []admissionregistrationv1.MutatingWebhook{
			{
				Name:                    "virt-launcher-pod-mutator.kubevirt.io",
				AdmissionReviewVersions: []string{"v1"},
				SideEffects:             &sideEffectNone,
				FailurePolicy:           &failurePolicy,
				ReinvocationPolicy:      &reinvocationPolicy,
				TimeoutSeconds:          &defaultTimeoutSeconds,
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
					},
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"pods"},
				}},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: installNamespace,
						Name:      VirtApiServiceName,
						Path:      &path,
					},
				},
				// Only match virt-launcher pods
				ObjectSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						virtv1.AppLabel: "virt-launcher",
					},
				},
			},
		},
	}
}
