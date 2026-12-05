package services

import (
	"fmt"

	k8sv1 "k8s.io/api/core/v1"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/config"
	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/storage/virtiofs"
	"kubevirt.io/kubevirt/pkg/util"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
)

func generateVirtioFSContainers(vmi *v1.VirtualMachineInstance, image string, config clusterConfigProvider) []k8sv1.Container {
	passthroughFSVolumes := make(map[string]struct{})
	for i := range vmi.Spec.Domain.Devices.Filesystems {
		passthroughFSVolumes[vmi.Spec.Domain.Devices.Filesystems[i].Name] = struct{}{}
	}
	if len(passthroughFSVolumes) == 0 {
		return nil
	}

	containers := []k8sv1.Container{}
	for _, volume := range vmi.Spec.Volumes {
		if _, isPassthroughFSVolume := passthroughFSVolumes[volume.Name]; isPassthroughFSVolume {
			// Skip ContainerPath volumes - they are handled by the pod mutating webhook
			// because external mutators inject the actual volumes after pod creation
			if volume.ContainerPath != nil {
				continue
			}
			resources := virtiofs.ResourcesForVirtioFSContainer(vmi.IsCPUDedicated(), vmi.IsCPUDedicated() || vmi.WantsToHaveQOSGuaranteed(), config)
			container := generateContainerFromVolume(&volume, image, resources, config.GetImagePullPolicy())
			// The pod-level MCS workaround only visits regular containers.
			if config.IsFeatureGateEnabled(featuregate.DockerSELinuxMCSWorkaround) {
				generateContainerSecurityContext(config.GetSELinuxLauncherType(), &container)
			}
			containers = append(containers, container)

		}
	}

	return containers
}

func isAutoMount(volume *v1.Volume) bool {
	// The template service sets pod.Spec.AutomountServiceAccountToken as true
	return volume.ServiceAccount != nil
}

func virtioFSMountPoint(volume *v1.Volume) string {
	volumeMountPoint := fmt.Sprintf("/%s", volume.Name)

	if volume.ConfigMap != nil {
		volumeMountPoint = config.GetConfigMapSourcePath(volume.Name)
	} else if volume.Secret != nil {
		volumeMountPoint = config.GetSecretSourcePath(volume.Name)
	} else if volume.ServiceAccount != nil {
		volumeMountPoint = config.ServiceAccountSourceDir
	} else if volume.DownwardAPI != nil {
		volumeMountPoint = config.GetDownwardAPISourcePath(volume.Name)
	}

	return volumeMountPoint
}

func generateContainerFromVolume(volume *v1.Volume, image string, resources k8sv1.ResourceRequirements, imagePullPolicy k8sv1.PullPolicy) k8sv1.Container {

	socketPath := virtiofs.VirtioFSSocketPath(volume.Name)
	socketPathArg := fmt.Sprintf("--socket-path=%s", socketPath)
	sourceArg := fmt.Sprintf("--shared-dir=%s", virtioFSMountPoint(volume))

	args := []string{socketPathArg, sourceArg, "--sandbox=none", "--cache=auto"}

	// If some files cannot be migrated, let's allow the migration to finish.
	// Mark these files as invalid, the guest will not be able to access any such files,
	// receiving only errors
	args = append(args, "--migration-on-error=guest-error")

	// This mode look up its file references paths by reading the symlinks in /proc/self/fd,
	// falling back to iterating through the shared directory (exhaustive search) to find those paths.
	// This migration mode doesn't require any privileges.
	args = append(args, "--migration-mode=find-paths")

	if volume.ServiceAccount != nil {
		// In K8s 1.36+, the Service Account symlink token file owner matches
		// the pod's `RunAsUser` UID
		// (see https://github.com/kubernetes/kubernetes/pull/137332).
		//
		// Because `/var/run/secrets/kubernetes.io/serviceaccount/` has the
		// sticky bit (`+t`) set, the guest kernel's protected symlinks feature
		// blocks the `root` user from following this symlink since the symlink
		// owner no longer matches the directory owner.
		// (see: https://github.com/kubevirt/kubevirt/issues/17792)
		//
		// Workaround: Force the symlink's owner to show up as UID 0.
		// This is safe because the `serviceaccount` mount point is read-only.
		mapUidToGuestRoot := fmt.Sprintf("--translate-uid=host:%d:0:1", util.NonRootUID)
		args = append(args, mapUidToGuestRoot)
	}

	volumeMounts := []k8sv1.VolumeMount{
		// This is required to pass socket to compute
		{
			Name:      virtiofs.VirtioFSContainers,
			MountPath: virtiofs.VirtioFSContainersMountBaseDir,
		},
	}

	if !isAutoMount(volume) {
		volumeMounts = append(volumeMounts, k8sv1.VolumeMount{
			Name:      volume.Name,
			MountPath: virtioFSMountPoint(volume),
		})
	}

	return k8sv1.Container{
		Name:            fmt.Sprintf("virtiofs-%s", volume.Name),
		Image:           image,
		ImagePullPolicy: imagePullPolicy,
		RestartPolicy:   pointer.P(k8sv1.ContainerRestartPolicyAlways),
		Command:         virtiofs.VirtiofsdCommand(socketPath),
		Args:            args,
		VolumeMounts:    volumeMounts,
		Resources:       resources,
		SecurityContext: &k8sv1.SecurityContext{
			RunAsUser:                pointer.P(int64(util.NonRootUID)),
			RunAsGroup:               pointer.P(int64(util.NonRootUID)),
			RunAsNonRoot:             new(true),
			AllowPrivilegeEscalation: new(false),
			Capabilities: &k8sv1.Capabilities{
				Drop: []k8sv1.Capability{
					"ALL",
				},
			},
		},
	}
}
