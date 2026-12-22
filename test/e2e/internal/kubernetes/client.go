// SPDX-FileCopyrightText: 2025 Dalibo <contact@dalibo.com>
//
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"fmt"
	"time"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	cloudnativepgv1 "github.com/cloudnative-pg/api/pkg/api/v1"
	apipgbackrest "github.com/dalibo/cnpg-i-pgbackrest/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
)

// may be we should use go-client instead ?!
type K8sClient struct {
	client    client.Client
	Cfg       *rest.Config
	ClientSet *kubernetes.Clientset
}

func addScheme(c client.Client) error {
	scheme := c.Scheme()
	apipgbackrest.AddKnownTypes(scheme)
	if err := certmanagerv1.AddToScheme(scheme); err != nil {
		return err
	}
	if err := cloudnativepgv1.AddToScheme(scheme); err != nil {
		return err
	}
	return nil
}

// Client helps to create a Kubernetes client
func Client() (*K8sClient, error) {
	conf, err := config.GetConfig()
	if err != nil {
		return nil, err
	}
	clientset, err := kubernetes.NewForConfig(conf)
	if err != nil {
		return nil, fmt.Errorf("can't create k8s clientset %w", err)
	}
	c, err := client.New(conf, client.Options{})
	if err != nil {
		return nil, fmt.Errorf("can't create k8s client %w", err)
	}
	if err := addScheme(c); err != nil {
		return nil, err
	}
	return &K8sClient{client: c, ClientSet: clientset, Cfg: conf}, nil
}

func (cl K8sClient) Get(
	ctx context.Context,
	key client.ObjectKey,
	obj client.Object,
	opts ...client.GetOption,
) error {
	return cl.client.Get(ctx, key, obj, opts...)
}

// wrap K8S.client Create function to ignore when an object already exist
func (cl K8sClient) Create(
	ctx context.Context,
	obj client.Object,
	opts ...client.CreateOption,
) error {
	if err := cl.client.Create(ctx, obj, opts...); err != nil && !errors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

func (cl K8sClient) Update(
	ctx context.Context,
	obj client.Object,
	opts ...client.UpdateOption,
) error {
	return cl.client.Update(ctx, obj, opts...)
}

func (cl K8sClient) Delete(
	ctx context.Context,
	obj client.Object,
	opts ...client.DeleteOption,
) error {
	return cl.client.Delete(ctx, obj, opts...)
}

func (cl K8sClient) CreateDeployment(ctx context.Context, manifest *appsv1.Deployment) error {
	err := cl.Create(ctx, manifest)
	if err != nil {
		return fmt.Errorf("can't deploy %w", err)
	}
	return nil
}

func (cl K8sClient) CreatePvc(
	ctx context.Context,
	namespace string,
	name string,
	size string,
) error {
	resourceSize, err := resource.ParseQuantity(size)
	if err != nil {
		return fmt.Errorf("invalid size format: %w", err)
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{
				corev1.ReadWriteOnce,
			},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resourceSize,
				},
			},
		},
	}
	if err := cl.Create(ctx, pvc); err != nil {
		return err
	}
	return nil
}

func (cl K8sClient) CreateNs(ctx context.Context, namespace string) error {
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: namespace,
		},
	}
	if err := cl.Create(ctx, ns); err != nil {
		return err
	}
	return nil
}

func (cl K8sClient) DeploymentIsReady(
	ctx context.Context,
	namespace string,
	name string,
	maxRetry uint,
	retryInterval uint,
) (bool, error) {
	deployment := &appsv1.Deployment{}
	deploymentFqdn := types.NamespacedName{Name: name, Namespace: namespace}
	err := cl.waitForObj(
		ctx,
		deploymentFqdn,
		maxRetry,
		retryInterval,
		deployment,
		func(_ client.Object, err error) (bool, error) {
			if errors.IsNotFound(err) {
				return false, nil
			}
			if err != nil {
				return false, fmt.Errorf("error to get deployment information %w", err)
			}
			if deployment.Status.AvailableReplicas != (*deployment.Spec.Replicas) {
				return false, nil
			}
			return true, nil
		})
	if err != nil {
		return false, err
	}
	return true, nil
}

type ConditionFunc func(obj client.Object, err error) (done bool, errOut error)

func (cl K8sClient) waitForObj(
	ctx context.Context,
	objName types.NamespacedName,
	maxRetry uint,
	retryInterval uint,
	obj client.Object,
	condition ConditionFunc,
) error {
	if maxRetry == 0 {
		return fmt.Errorf("maxRetry should be non-zero value")
	}

	timeout := time.Duration(maxRetry) * time.Duration(retryInterval) * time.Second
	// may be replace by PollUntilContextTimeout and let the call build the adequate ctx
	err := wait.PollUntilContextTimeout(
		ctx,
		time.Duration(retryInterval)*time.Second,
		timeout,
		true,
		func(ctx context.Context) (bool, error) {
			err := cl.client.Get(ctx, objName, obj)
			return condition(obj, err)
		},
	)

	if err != nil {
		return fmt.Errorf(
			"timeout waiting for object %s in namespace %s: %w",
			objName.Name,
			objName.Namespace,
			err,
		)
	}

	return nil
}

func (cl K8sClient) PodIsReady(
	ctx context.Context,
	namespace string,
	name string,
	maxRetry uint,
	retryInterval uint,
) (bool, error) {
	podName := types.NamespacedName{Name: name, Namespace: namespace}
	pod := &corev1.Pod{}
	err := cl.waitForObj(
		ctx,
		podName,
		maxRetry,
		retryInterval,
		pod,
		func(_ client.Object, err error) (bool, error) {
			if err != nil {
				if errors.IsNotFound(err) {
					return false, nil
				}
				return true, err
			}
			ps := pod.Status
			if ps.Phase == corev1.PodFailed {
				return true, fmt.Errorf("pod entered Failed phase")
			}
			for _, c := range ps.Conditions {
				if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
					return true, nil
				}
			}
			return false, nil
		},
	)
	if err != nil {
		return false, err
	}
	return true, nil
}

func (cl K8sClient) PodIsAbsent(
	ctx context.Context,
	namespace string,
	name string,
	maxRetry uint,
	retryInterval uint,
) (bool, error) {
	podName := types.NamespacedName{Name: name, Namespace: namespace}
	pod := &corev1.Pod{}
	err := cl.waitForObj(
		ctx,
		podName,
		maxRetry,
		retryInterval,
		pod,
		func(_ client.Object, err error) (bool, error) {
			if err != nil {
				if errors.IsNotFound(err) {
					return true, nil // pod is gone
				}
				return true, err
			}
			return false, nil // still exists
		},
	)

	if err != nil {
		return false, err
	}

	return true, nil
}

func (cl K8sClient) CreateSelfsignedIssuer(
	ctx context.Context,
	namespace string,
	issuerName string,
) error {
	issuer := &certmanagerv1.ClusterIssuer{
		ObjectMeta: metav1.ObjectMeta{
			Name:      issuerName,
			Namespace: namespace,
		},
		Spec: certmanagerv1.IssuerSpec{
			IssuerConfig: certmanagerv1.IssuerConfig{
				SelfSigned: &certmanagerv1.SelfSignedIssuer{},
			},
		},
	}
	if err := cl.Create(ctx, issuer); err != nil {
		return fmt.Errorf("failed to create ClusterIssuer: %w", err)
	}
	return nil
}

type CertificateSpec struct {
	AltName          []string
	CommonName       string
	IssuerName       string
	Name             string
	SecretName       string
	DurationInMinute int
}

func (cl K8sClient) CreateCertificate(
	ctx context.Context,
	namespace string,
	certSpec CertificateSpec,
) error {

	cert := &certmanagerv1.Certificate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      certSpec.Name,
			Namespace: namespace,
		},
		Spec: certmanagerv1.CertificateSpec{
			SecretName: certSpec.SecretName,
			Duration: &metav1.Duration{
				Duration: time.Minute * time.Duration(certSpec.DurationInMinute),
			},
			IssuerRef: cmmeta.IssuerReference{
				Name: certSpec.IssuerName,
				Kind: "ClusterIssuer",
			},
			CommonName: certSpec.CommonName,
			DNSNames:   certSpec.AltName,
		},
	}
	if err := cl.Create(ctx, cert); err != nil {
		return err
	}
	return nil
}

func (cl K8sClient) CreateService(
	ctx context.Context,
	namespace string,
	serviceName string,
	selector map[string]string,
	srcPort int32,
	dstPort intstr.IntOrString,
) error {

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      serviceName,
			Namespace: namespace,
		},
		Spec: corev1.ServiceSpec{
			Selector: selector,
			Ports: []corev1.ServicePort{
				{
					Port:       srcPort,
					TargetPort: dstPort,
					Protocol:   corev1.ProtocolTCP,
				},
			},
			Type: corev1.ServiceTypeClusterIP, // Internal Service (default)
		},
	}
	if err := cl.Create(ctx, svc); err != nil {
		return fmt.Errorf("failed to create service: %w", err)
	}
	return nil
}

func (cl K8sClient) JobIsCompleted(
	ctx context.Context,
	namespace string,
	name string,
	maxRetry uint,
	retryInterval uint,
) (bool, error) {

	jobName := types.NamespacedName{
		Name:      name,
		Namespace: namespace,
	}

	job := &batchv1.Job{}

	err := cl.waitForObj(
		ctx,
		jobName,
		maxRetry,
		retryInterval,
		job,
		func(_ client.Object, err error) (bool, error) {
			if err != nil {
				if errors.IsNotFound(err) {
					return false, nil
				}
				return false, err
			}

			// Check for successful completion
			if job.Status.Succeeded > 0 {
				return true, nil
			}

			// Check for failure (respecting backoffLimit if defined)
			if job.Status.Failed > 0 {
				return false, fmt.Errorf("job failed")
			}

			return false, nil
		},
	)

	if err != nil {
		return false, fmt.Errorf(
			"timeout waiting for job %s in namespace %s: %w",
			name,
			namespace,
			err,
		)
	}

	return true, nil
}
