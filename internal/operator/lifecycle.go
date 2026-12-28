// SPDX-FileCopyrightText: 2025 Dalibo <contact@dalibo.com>
//
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	"github.com/cloudnative-pg/cnpg-i-machinery/pkg/pluginhelper/decoder"
	"github.com/cloudnative-pg/cnpg-i-machinery/pkg/pluginhelper/object"
	"github.com/cloudnative-pg/cnpg-i/pkg/lifecycle"
	"github.com/cloudnative-pg/machinery/pkg/log"
	pluginv1 "github.com/dalibo/cnpg-i-pgbackrest/api/v1"
	"github.com/dalibo/cnpg-i-pgbackrest/internal/config"
	"github.com/dalibo/cnpg-i-pgbackrest/internal/metadata"
	"github.com/dalibo/cnpg-i-pgbackrest/internal/pgbackrest"
	"github.com/dalibo/cnpg-i-pgbackrest/internal/utils"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	SIDECAR_NAME string = "plugin-pgbackrest"
)

// LifecycleImplementation is the implementation of the lifecycle handler
type LifecycleImplementation struct {
	lifecycle.UnimplementedOperatorLifecycleServer
	Client client.Client
}

// GetCapabilities exposes the lifecycle capabilities
func (impl LifecycleImplementation) GetCapabilities(
	_ context.Context,
	_ *lifecycle.OperatorLifecycleCapabilitiesRequest,
) (*lifecycle.OperatorLifecycleCapabilitiesResponse, error) {
	return &lifecycle.OperatorLifecycleCapabilitiesResponse{
		LifecycleCapabilities: []*lifecycle.OperatorLifecycleCapabilities{
			{
				Group: "",
				Kind:  "Pod",
				OperationTypes: []*lifecycle.OperatorOperationType{
					{
						Type: lifecycle.OperatorOperationType_TYPE_CREATE,
					},
					{
						Type: lifecycle.OperatorOperationType_TYPE_EVALUATE,
					},
				},
			},
			{
				Group: batchv1.GroupName,
				Kind:  "Job",
				OperationTypes: []*lifecycle.OperatorOperationType{
					{
						Type: lifecycle.OperatorOperationType_TYPE_CREATE,
					},
				},
			},
		},
	}, nil
}

func (impl LifecycleImplementation) LifecycleHook(
	ctx context.Context,
	request *lifecycle.OperatorLifecycleRequest,
) (*lifecycle.OperatorLifecycleResponse, error) {
	contextLogger := log.FromContext(ctx).WithName("lifecycle")
	contextLogger.Info("Lifecycle hook reconciliation start")

	// retrieve information about current object manipulated by the request
	operation := request.GetOperationType().GetType().Enum()
	if operation == nil {
		return nil, errors.New("no operation set")
	}

	kind, err := object.GetKind(request.GetObjectDefinition())
	if err != nil {
		return nil, err
	}

	var cluster cnpgv1.Cluster
	if err := decoder.DecodeObjectLenient(request.GetClusterDefinition(), &cluster); err != nil {
		return nil, err
	}
	pluginConfig, err := config.NewFromCluster(&cluster)
	if err != nil {
		return nil, fmt.Errorf("can't parse user parameters: %w", err)
	}
	switch kind {
	case "Pod":
		return impl.reconcilePod(ctx, &cluster, request, pluginConfig)
	case "Job":
		return impl.reconcileJob(ctx, &cluster, request)
	default:
		return nil, fmt.Errorf("unsupported kind: %s", kind)
	}
}

// getCNPGJobRole gets the role associated to a CNPG job
func getCNPGJobRole(job *batchv1.Job) string {
	const jobRoleLabelSuffix = "/jobRole"
	for k, v := range job.Spec.Template.Labels {
		if strings.HasSuffix(k, jobRoleLabelSuffix) {
			return v
		}
	}
	return ""
}

func (impl LifecycleImplementation) reconcileJob(
	ctx context.Context,
	cluster *cnpgv1.Cluster,
	request *lifecycle.OperatorLifecycleRequest,
) (*lifecycle.OperatorLifecycleResponse, error) {
	logger := log.FromContext(ctx).WithName("lifecycle")

	if p := cluster.GetRecoverySourcePlugin(); p == nil || p.Name != metadata.PluginName {
		logger.Debug("cluster does not use the this plugin for recovery, skipping")
		return nil, nil
	}

	logger.Info("we are on reconcile job func")

	var job batchv1.Job
	if err := decoder.DecodeObjectStrict(
		request.GetObjectDefinition(),
		&job,
		batchv1.SchemeGroupVersion.WithKind("Job"),
	); err != nil {
		return nil, err
	}

	role := getCNPGJobRole(&job)
	if role != "full-recovery" {
		logger.Debug("job is not a recovery job, skipping")
		return nil, nil
	}

	mutatedJob := job.DeepCopy()
	podSpec := &mutatedJob.Spec.Template.Spec

	sidecarContainer := &corev1.Container{Args: []string{"restore"}}
	sidecarContainer.Name = "pgbackrest-sidecar"
	reconcilePodSpec(cluster, podSpec, role, sidecarContainer, false)

	// Inject plugin-specific volume mounts
	// only needed here, for postgres container, it's done by the CNPG machenery
	utils.InjectPluginVolumeMount(podSpec, role)
	if err := utils.AddVolumeMountsFromContainer(
		sidecarContainer,
		role,
		podSpec.Containers,
	); err != nil {
		return nil, err
	}

	// update sidecar container with our own container
	found := false
	for i := range podSpec.InitContainers {
		if podSpec.InitContainers[i].Name == sidecarContainer.Name {
			podSpec.InitContainers[i] = *sidecarContainer
			found = true
			break
		}
	}
	// if our sidecar does not exist, let's add it
	if !found {
		podSpec.InitContainers = append(podSpec.InitContainers, *sidecarContainer)
	}

	patch, err := object.CreatePatch(mutatedJob, &job)
	if err != nil {
		return nil, err
	}

	logger.Debug("Patched Job", "content", string(patch))
	return &lifecycle.OperatorLifecycleResponse{JsonPatch: patch}, nil
}

func reconcilePodSpec(
	cluster *cnpgv1.Cluster,
	spec *corev1.PodSpec,
	mainContainerName string,
	containerConfig *corev1.Container,
	isExporter bool,
) {
	baseProbe := &corev1.Probe{
		FailureThreshold: 10,
		TimeoutSeconds:   10,
		ProbeHandler: corev1.ProbeHandler{
			Exec: &corev1.ExecAction{
				Command: []string{
					"/app/bin/cnpg-i-pgbackrest",
					"healthcheck",
					"unix",
				},
			},
		},
	}
	// Set required fields
	img := "pgbackrest-sidecar"
	if isExporter {
		img = "pgbackrest-sidecar-exporter"
		if i, ok := os.LookupEnv("SIDECAR_EXPORTER_IMAGE"); ok {
			img = i
		}
	} else if i, ok := os.LookupEnv("SIDECAR_IMAGE"); ok {
		img = i
	}
	containerConfig.Image = img
	containerConfig.ImagePullPolicy = cluster.Spec.ImagePullPolicy
	containerConfig.SecurityContext = &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		RunAsNonRoot:             ptr.To(true),
		Privileged:               ptr.To(false),
		ReadOnlyRootFilesystem:   ptr.To(true),
		SeccompProfile: &corev1.SeccompProfile{
			Type: corev1.SeccompProfileTypeRuntimeDefault,
		},
		Capabilities: &corev1.Capabilities{
			Drop: []corev1.Capability{"ALL"},
		},
	}
	containerConfig.Env = envFromContainer(mainContainerName, spec, containerConfig.Env)
	containerConfig.StartupProbe = baseProbe.DeepCopy()
	containerConfig.RestartPolicy = ptr.To(corev1.ContainerRestartPolicyAlways)
	object.InjectPluginVolumeSpec(spec)
}

func envFromContainer(
	srcContainerName string,
	srcPod *corev1.PodSpec,
	destEnvVar []corev1.EnvVar,
) []corev1.EnvVar {
	var env []corev1.EnvVar
	existing := make(map[string]struct{}, len(destEnvVar))
	for _, d := range destEnvVar {
		existing[d.Name] = struct{}{}
	}
	var oriContainer *corev1.Container
	for i := range srcPod.Containers {
		if srcPod.Containers[i].Name == srcContainerName {
			oriContainer = &srcPod.Containers[i]
			break
		}
	}
	if oriContainer != nil {
		for _, srcEnv := range oriContainer.Env {
			if _, ok := existing[srcEnv.Name]; !ok {
				env = append(env, srcEnv)
			}
		}
	}
	return env
}

func (impl LifecycleImplementation) requestPVC(
	ctx context.Context,
	stClass,
	stSize string,
	cluster *cnpgv1.Cluster,
	pod *corev1.Pod,
) (string, error) {
	name := pod.Name + "-pgbackrest-spool"
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: cluster.Namespace,
			Name:      name,
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         cnpgv1.SchemeGroupVersion.String(),
					Kind:               cluster.Kind,
					Name:               cluster.Name,
					UID:                cluster.UID,
					BlockOwnerDeletion: ptr.To(true),
				},
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &stClass,
			AccessModes: []corev1.PersistentVolumeAccessMode{
				corev1.ReadWriteOnce,
			},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse(stSize),
				},
			},
		},
	}
	// Create PVC if it does not exist
	err := impl.Client.Create(ctx, pvc)
	return name, client.IgnoreAlreadyExists(err)
}

// returns the configured size for the spool WAL volume.
//
// The size is determined by using the following precedence:
//   - If pluginStorageConfig is non-nil and specifies a non-empty Size, that value is returned.
//   - Otherwise, if walStorageConfig is non-nil and specifies a non-empty Size, that value is returned.
//   - If neither configuration provides a size, the default value "1Gi" is returned.
//
// the plugin specific storage configuration overrides the general WAL storage configuration, while still
// using a fallback (1Gi) size.
func getSpoolWALSize(
	walStorageConfig *cnpgv1.StorageConfiguration,
	pluginStorageConfig *pluginv1.StorageConfig,
) string {
	if pluginStorageConfig != nil && pluginStorageConfig.Size != "" {
		return pluginStorageConfig.Size
	}
	if walStorageConfig != nil && walStorageConfig.Size != "" {
		return walStorageConfig.Size
	}
	return "1Gi"
}

func (impl LifecycleImplementation) injectWALVolume(
	ctx context.Context,
	pluginConfig *config.PluginConfiguration,
	pod *corev1.Pod,
	cluster *cnpgv1.Cluster,
) error {
	// Retrieve the custom resource's plugin configuration
	var pc pluginv1.PluginConfig
	if err := impl.getSharedPluginConfig(ctx, &pc, pluginConfig); err != nil {
		return err
	}

	// search for sidecar container
	sidecar := -1
	for i, ic := range pod.Spec.InitContainers {
		if ic.Name == SIDECAR_NAME {
			sidecar = i
			break
		}
	}
	if sidecar == -1 {
		return fmt.Errorf("sidecar container %q not found", SIDECAR_NAME)
	}

	// create a PVC based on plugin config (or WAL size with fallback to 1Gi if required)
	stSize := getSpoolWALSize(cluster.Spec.WalStorage, pc.Spec.StorageConfig)
	pvcName, err := impl.requestPVC(ctx, pc.Spec.StorageConfig.StorageClass, stSize, cluster, pod)
	if err != nil {
		return err
	}

	// Inject the volume and volume mount into the Pod Spec
	volName := fmt.Sprintf("%s-wal-vol", pod.Name)

	pod.Spec.Volumes = utils.EnsureVolume(
		pod.Spec.Volumes,
		corev1.Volume{
			Name: volName,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: pvcName,
				},
			},
		},
	)

	pod.Spec.InitContainers[sidecar].VolumeMounts = utils.EnsureVolumeMount(
		pod.Spec.InitContainers[sidecar].VolumeMounts,
		corev1.VolumeMount{
			Name:      volName,
			MountPath: "/var/spool/pgbackrest",
		},
	)

	return nil
}

func (impl LifecycleImplementation) getSharedPluginConfig(
	ctx context.Context,
	pc *pluginv1.PluginConfig,
	pluginConfig *config.PluginConfiguration,
) error {
	if pluginConfig.PluginConfigRef != "" {
		// first retrieve shared plugin config
		key := types.NamespacedName{
			Namespace: pluginConfig.Cluster.Namespace,
			Name:      pluginConfig.PluginConfigRef,
		}
		return impl.Client.Get(ctx, key, pc)
	}
	return nil
}

func createPatch(
	logger log.Logger,
	original, mutated *corev1.Pod,
) (*lifecycle.OperatorLifecycleResponse, error) {
	patch, err := object.CreatePatch(mutated, original)
	if err != nil {
		return nil, err
	}

	logger.Info("patched object", "patch", string(patch))
	return &lifecycle.OperatorLifecycleResponse{
		JsonPatch: patch,
	}, nil
}

func (impl LifecycleImplementation) reconcileWALVolume(
	ctx context.Context,
	cluster *cnpgv1.Cluster,
	request *lifecycle.OperatorLifecycleRequest,
	pluginConfig *config.PluginConfiguration,
	mutated *corev1.Pod,
) error {
	// If a plugin configuration is defined and a stanza can be retrieved,
	// inject the WAL volume only when async archiving is enabled and ProcessMax != 1.
	if pluginConfig.PluginConfigRef == "" || pluginConfig.StanzaRef == "" {
		return nil
	}

	stanza, err := config.GetStanza(
		ctx,
		request,
		impl.Client,
		(*config.PluginConfiguration).GetStanzaRef,
	)
	if err != nil {
		return err
	}

	conf := stanza.Spec.Configuration
	if conf.ProcessMax != 1 && conf.Archive.Async {
		if err := impl.injectWALVolume(ctx, pluginConfig, mutated, cluster); err != nil {
			return err
		}
	}

	return nil
}

// reconcilePod handles lifecycle reconciliation and injects the sidecar
func (impl LifecycleImplementation) reconcilePod(
	ctx context.Context,
	cluster *cnpgv1.Cluster,
	request *lifecycle.OperatorLifecycleRequest,
	pluginConfig *config.PluginConfiguration,
) (*lifecycle.OperatorLifecycleResponse, error) {

	logger := log.FromContext(ctx).WithName("lifecycle")

	// Decode pod
	pod, err := decoder.DecodePodJSON(request.GetObjectDefinition())
	if err != nil {
		return nil, err
	}
	logger.Info("reconciling pod", "pod name", pod.Name)

	if pluginConfig.StanzaRef == "" && pluginConfig.ReplicaStanzaRef == "" {
		return createPatch(logger, pod, pod)
	}

	var pc pluginv1.PluginConfig
	if err := impl.getSharedPluginConfig(ctx, &pc, pluginConfig); err != nil {
		return nil, err
	}

	// Build the container config using envVars from caller
	sidecar := corev1.Container{Args: []string{"instance"}}
	sidecar.Name = "plugin-pgbackrest"
	if pluginConfig.BackupStandby {
		sidecar.Ports = []corev1.ContainerPort{{
			Name: "dalibo-backup", ContainerPort: pgbackrest.StandbyPort, Protocol: corev1.ProtocolTCP,
		}}
	}
	if pc.Spec.Resources != nil {
		sidecar.Resources = *pc.Spec.Resources
	}

	mutatedPod := pod.DeepCopy()
	// Reuse reconcilePodSpec to mutate PodSpec
	reconcilePodSpec(cluster, &mutatedPod.Spec, "postgres", &sidecar, false)
	if err := object.InjectPluginInitContainerSidecarSpec(&mutatedPod.Spec, &sidecar, true); err != nil {
		return nil, err
	}

	// inject sidecar exporter if requested
	if pc.Spec.ExporterConfig != nil {
		sidecarExporter := corev1.Container{Args: []string{"exporter"}}
		sidecarExporter.Name = "plugin-pgbackrest-exporter"
		sidecarExporter.Ports = []corev1.ContainerPort{
			{
				ContainerPort: 9854,
				Protocol:      corev1.ProtocolTCP,
			},
		}
		reconcilePodSpec(cluster, &mutatedPod.Spec, "postgres", &sidecarExporter, true)
		if pc.Spec.ExporterConfig.Resources != nil {
			sidecarExporter.Resources = *pc.Spec.ExporterConfig.Resources
		}
		if err := object.InjectPluginInitContainerSidecarSpec(
			&mutatedPod.Spec,
			&sidecarExporter,
			true,
		); err != nil {
			return nil, err
		}
	}

	if err := impl.reconcileWALVolume(ctx, cluster, request, pluginConfig, mutatedPod); err != nil {
		return nil, err
	}

	return createPatch(logger, pod, mutatedPod)
}
