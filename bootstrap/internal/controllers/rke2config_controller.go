/*
Copyright 2022 SUSE.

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

package controllers

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"go.yaml.in/yaml/v4"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	kubeyaml "sigs.k8s.io/yaml"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/cluster-api/controllers/remote"
	"sigs.k8s.io/cluster-api/feature"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/patch"

	bootstrapv1 "github.com/rancher/cluster-api-provider-rke2/bootstrap/api/v1beta2"
	"github.com/rancher/cluster-api-provider-rke2/bootstrap/internal/cloudinit"
	"github.com/rancher/cluster-api-provider-rke2/bootstrap/internal/ignition"
	"github.com/rancher/cluster-api-provider-rke2/bootstrap/internal/ignition/butane"
	controlplanev1 "github.com/rancher/cluster-api-provider-rke2/controlplane/api/v1beta2"
	"github.com/rancher/cluster-api-provider-rke2/pkg/consts"
	"github.com/rancher/cluster-api-provider-rke2/pkg/locking"
	"github.com/rancher/cluster-api-provider-rke2/pkg/rke2"
	"github.com/rancher/cluster-api-provider-rke2/pkg/secret"
	bsutil "github.com/rancher/cluster-api-provider-rke2/pkg/util"
)

const (
	filePermissions  string = "0640"
	registrationPort int    = 9345
	tokenPrefix      string = "-token"
)

// RKE2ConfigReconciler reconciles a Rke2Config object.
type RKE2ConfigReconciler struct {
	client.Client

	RKE2InitLock        RKE2InitLock
	Scheme              *runtime.Scheme
	SecretCachingClient client.Client
	ClusterCache        clustercache.ClusterCache

	joinServers roundRobin
}

const (
	// DefaultManifestDirectory is the default directory to store kubernetes manifests that RKE2 will deploy automatically.
	DefaultManifestDirectory string = "/var/lib/rancher/rke2/server/manifests"

	// DefaultRequeueAfter is the default requeue time.
	DefaultRequeueAfter time.Duration = 20 * time.Second
	defaultTokenLength                = 16
)

//+kubebuilder:rbac:groups=bootstrap.cluster.x-k8s.io,resources=rke2configs;rke2configs/status;rke2configs/finalizers,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=rke2controlplanes;rke2controlplanes/status,verbs=get;list;watch
//+kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters;clusters/status;machinesets;machines;machines/status;machinepools;machinepools/status,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=secrets;events;configmaps,verbs=get;list;watch;create;update;patch;delete

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *RKE2ConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (res ctrl.Result, rerr error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconcile RKE2Config")

	scope, err := NewScope(ctx, req, r.Client)
	if err != nil {
		if errors.Is(err, ErrRKE2ConfigNotFound) {
			logger.Info("RKE2Config not found. Nothing to do.")

			return ctrl.Result{}, nil
		}

		if errors.Is(err, ErrNoRKE2ConfigOwner) {
			logger.Info("RKE2Config has no owner yet.")

			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, fmt.Errorf("initializing RKE2Config scope: %w", err)
	}

	if annotations.IsPaused(scope.Cluster, scope.Config) {
		logger.Info("Reconciliation is paused for this object")

		return ctrl.Result{}, nil
	}

	// Initialize the patch helper.
	patchHelper, err := patch.NewHelper(scope.Config, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Attempt to Patch the RKE2Config object and status after each reconciliation if no error occurs.
	defer func() {
		if err := conditions.SetSummaryCondition(scope.Config, scope.Config, bootstrapv1.RKE2ConfigReadyCondition,
			conditions.ForConditionTypes{
				bootstrapv1.RKE2ConfigDataSecretAvailableCondition,
				bootstrapv1.RKE2ConfigCertificatesAvailableCondition,
			},
			// Using a custom merge strategy to override reasons applied during merge and to ignore some
			// info message so the ready condition aggregation in other resources is less noisy.
			conditions.CustomMergeStrategy{
				MergeStrategy: conditions.DefaultMergeStrategy(
					// Use custom reasons.
					conditions.ComputeReasonFunc(conditions.GetDefaultComputeMergeReasonFunc(
						bootstrapv1.RKE2ConfigNotReadyReason,
						bootstrapv1.RKE2ConfigReadyUnknownReason,
						bootstrapv1.RKE2ConfigReadyReason,
					)),
				),
			},
		); err != nil {
			rerr = kerrors.NewAggregate([]error{rerr, err})
		}

		patchOpts := []patch.Option{
			patch.WithOwnedConditions{Conditions: []string{
				clusterv1.PausedCondition,
				bootstrapv1.RKE2ConfigReadyCondition,
				bootstrapv1.RKE2ConfigDataSecretAvailableCondition,
				bootstrapv1.RKE2ConfigCertificatesAvailableCondition,
			}},
		}
		if rerr == nil {
			patchOpts = append(patchOpts, patch.WithStatusObservedGeneration{})
		}

		if err := patchHelper.Patch(ctx, scope.Config, patchOpts...); err != nil {
			rerr = kerrors.NewAggregate([]error{rerr, err})
		}
	}()

	// Ignore deleted RKE2Configs.
	if !scope.Config.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	if !ptr.Deref(scope.Cluster.Status.Initialization.InfrastructureProvisioned, false) {
		logger.Info("Infrastructure machine not yet ready")
		conditions.Set(scope.Config, metav1.Condition{
			Type:    bootstrapv1.RKE2ConfigDataSecretAvailableCondition,
			Status:  metav1.ConditionFalse,
			Reason:  bootstrapv1.RKE2ConfigDataSecretNotAvailableReason,
			Message: "Waiting for Cluster status.initialization.infrastructureProvisioned to be true",
		})

		return ctrl.Result{Requeue: true}, nil
	}

	// Reconcile status for machines that already have a secret reference, but our status isn't up to date.
	// This case solves the pivoting scenario (or a backup restore) which doesn't preserve the status subresource on objects.
	if scope.HasMachineOwner() {
		dataSecretCreated := ptr.Deref(scope.Config.Status.Initialization.DataSecretCreated, false)
		if scope.Machine.Spec.Bootstrap.DataSecretName != nil && (!dataSecretCreated || scope.Config.Status.DataSecretName == nil) {
			scope.Config.Status.Initialization.DataSecretCreated = new(true)
			scope.Config.Status.DataSecretName = scope.Machine.Spec.Bootstrap.DataSecretName
			conditions.Set(scope.Config, metav1.Condition{
				Type:   bootstrapv1.RKE2ConfigDataSecretAvailableCondition,
				Status: metav1.ConditionTrue,
				Reason: bootstrapv1.RKE2ConfigDataSecretAvailableReason,
			})
			conditions.Set(scope.Config, metav1.Condition{
				Type:   bootstrapv1.RKE2ConfigCertificatesAvailableCondition,
				Status: metav1.ConditionTrue,
				Reason: bootstrapv1.RKE2ConfigCertificatesAvailableReason,
			})
		}
	}

	// Reconcile status for machine pools that already have a secret reference, but our status isn't up to date.
	// This case solves the pivoting scenario (or a backup restore) which doesn't preserve the status subresource on objects.
	if scope.HasMachinePoolOwner() {
		if scope.MachinePool.Spec.Template.Spec.Bootstrap.DataSecretName != nil &&
			(!ptr.Deref(scope.Config.Status.Initialization.DataSecretCreated, false) || scope.Config.Status.DataSecretName == nil) {
			scope.Config.Status.Initialization.DataSecretCreated = new(true)
			scope.Config.Status.DataSecretName = scope.MachinePool.Spec.Template.Spec.Bootstrap.DataSecretName
			conditions.Set(scope.Config, metav1.Condition{
				Type:   bootstrapv1.RKE2ConfigDataSecretAvailableCondition,
				Status: metav1.ConditionTrue,
				Reason: bootstrapv1.RKE2ConfigDataSecretAvailableReason,
			})
			conditions.Set(scope.Config, metav1.Condition{
				Type:   bootstrapv1.RKE2ConfigCertificatesAvailableCondition,
				Status: metav1.ConditionTrue,
				Reason: bootstrapv1.RKE2ConfigCertificatesAvailableReason,
			})
		}
	}
	// Status is ready means a config has been generated.
	if ptr.Deref(scope.Config.Status.Initialization.DataSecretCreated, false) {
		if scope.HasMachineOwner() && !scope.HasControlPlaneOwner() && !util.IsControlPlaneMachine(scope.Machine) &&
			len(scope.Config.Spec.AgentConfig.NodeAnnotations) > 0 {
			return r.reconcileWorkerNodeAnnotations(ctx, scope)
		}

		// In any other case just return as the config is already generated and need not be generated again.
		return ctrl.Result{}, nil
	}

	// Note: can't use IsFalse here because we need to handle the absence of the condition as well as false.
	if !conditions.IsTrue(scope.Cluster, clusterv1.ClusterControlPlaneInitializedCondition) {
		return r.handleClusterNotInitialized(ctx, scope)
	}

	// Unlock any locks that might have been set during init process
	r.RKE2InitLock.Unlock(ctx, scope.Cluster)

	// it's a control plane join
	if scope.HasControlPlaneOwner() {
		return r.joinControlplane(ctx, scope)
	}

	// It's a worker join
	// GetTheControlPlane for the worker
	wkControlPlane := controlplanev1.RKE2ControlPlane{}

	err = r.Get(ctx, types.NamespacedName{
		Namespace: scope.Cluster.Namespace,
		Name:      scope.Cluster.Spec.ControlPlaneRef.Name,
	}, &wkControlPlane)
	if err != nil {
		scope.Logger.Info("Unable to find control plane object for owning Cluster", "error", err)

		return ctrl.Result{Requeue: true}, nil
	}

	scope.ControlPlane = &wkControlPlane

	return r.joinWorker(ctx, scope)
}

// SetupWithManager sets up the controller with the Manager.
func (r *RKE2ConfigReconciler) SetupWithManager(
	ctx context.Context, mgr ctrl.Manager, clientQPS float32,
	clientBurst, clusterCacheConcurrency, concurrency int,
) error {
	if r.RKE2InitLock == nil {
		r.RKE2InitLock = locking.NewControlPlaneInitMutex(mgr.GetClient())
	}

	if r.ClusterCache == nil {
		clusterCache, err := clustercache.SetupWithManager(ctx, mgr, clustercache.Options{
			SecretClient: r.SecretCachingClient,
			Client: clustercache.ClientOptions{
				QPS:       clientQPS,
				Burst:     clientBurst,
				UserAgent: remote.DefaultClusterAPIUserAgent("rke2-bootstrap-controller"),
				Cache: clustercache.ClientCacheOptions{
					DisableFor: []client.Object{
						&corev1.ConfigMap{},
						&corev1.Secret{},
					},
				},
			},
		}, controller.Options{
			MaxConcurrentReconciles: clusterCacheConcurrency,
		})
		if err != nil {
			return fmt.Errorf("unable to create cluster cache tracker: %w", err)
		}

		r.ClusterCache = clusterCache
	}

	builder := ctrl.NewControllerManagedBy(mgr).
		For(&bootstrapv1.RKE2Config{}).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: concurrency,
		}).
		Watches(
			&clusterv1.Machine{},
			handler.EnqueueRequestsFromMapFunc(r.MachineToBootstrapMapFunc),
		).
		Watches(
			&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(r.ClusterToRKE2Configs),
		)

	if feature.Gates.Enabled(feature.MachinePool) {
		builder = builder.Watches(
			&clusterv1.MachinePool{},
			handler.EnqueueRequestsFromMapFunc(r.MachinePoolToBootstrapMapFunc),
		)
	}

	return builder.Complete(r)
}

// MachineToBootstrapMapFunc is a handler.ToRequestsFunc to be used to enqueue
// request for reconciliation of RKE2Config.
func (r *RKE2ConfigReconciler) MachineToBootstrapMapFunc(_ context.Context, o client.Object) []ctrl.Request {
	m, ok := o.(*clusterv1.Machine)
	if !ok {
		panic(fmt.Sprintf("Expected a Machine but got a %T", o))
	}

	result := []ctrl.Request{}

	if m.Spec.Bootstrap.ConfigRef.IsDefined() && m.Spec.Bootstrap.ConfigRef.GroupKind() == bootstrapv1.GroupVersion.WithKind("RKE2Config").GroupKind() {
		result = append(result, ctrl.Request{Namespace: m.Namespace, Name: m.Spec.Bootstrap.ConfigRef.Name})
	}

	return result
}

// MachinePoolToBootstrapMapFunc is a handler.ToRequestsFunc to be used to enqueue
// request for reconciliation of RKE2Config.
func (r *RKE2ConfigReconciler) MachinePoolToBootstrapMapFunc(_ context.Context, o client.Object) []ctrl.Request {
	m, ok := o.(*clusterv1.MachinePool)
	if !ok {
		panic(fmt.Sprintf("Expected a Machine but got a %T", o))
	}

	result := []ctrl.Request{}

	spec := m.Spec.Template.Spec

	if spec.Bootstrap.ConfigRef.IsDefined() && spec.Bootstrap.ConfigRef.GroupKind() == bootstrapv1.GroupVersion.WithKind("RKE2Config").GroupKind() {
		result = append(result, ctrl.Request{Namespace: m.Namespace, Name: m.Spec.Template.Spec.Bootstrap.ConfigRef.Name})
	}

	return result
}

// ClusterToRKE2Configs is a handler.ToRequestsFunc to be used to enqueue
// requests for reconciliation of RKE2Configs.
func (r *RKE2ConfigReconciler) ClusterToRKE2Configs(ctx context.Context, o client.Object) []ctrl.Request {
	result := []ctrl.Request{}

	c, ok := o.(*clusterv1.Cluster)
	if !ok {
		panic(fmt.Sprintf("Expected a Cluster but got a %T", o))
	}

	selectors := []client.ListOption{
		client.InNamespace(c.Namespace),
		client.MatchingLabels{
			clusterv1.ClusterNameLabel: c.Name,
		},
	}

	machineList := &clusterv1.MachineList{}
	if err := r.List(ctx, machineList, selectors...); err != nil {
		return nil
	}

	for _, machine := range machineList.Items {
		if machine.Spec.Bootstrap.ConfigRef.IsDefined() {
			if machine.Spec.Bootstrap.ConfigRef.Kind == "RKE2Config" {
				result = append(result, ctrl.Request{
					Namespace: machine.Namespace,
					Name:      machine.Spec.Bootstrap.ConfigRef.Name,
				})
			}
		}
	}

	if feature.Gates.Enabled(feature.MachinePool) {
		machinePoolList := &clusterv1.MachinePoolList{}
		if err := r.List(ctx, machinePoolList, selectors...); err != nil {
			return nil
		}

		for _, machinePool := range machinePoolList.Items {
			if machinePool.Spec.Template.Spec.Bootstrap.ConfigRef.IsDefined() {
				if machinePool.Spec.Template.Spec.Bootstrap.ConfigRef.Kind == "RKE2Config" {
					result = append(result, ctrl.Request{
						Namespace: machinePool.Namespace,
						Name:      machinePool.Spec.Template.Spec.Bootstrap.ConfigRef.Name,
					})
				}
			}
		}
	}

	return result
}

// handleClusterNotInitialized handles the first control plane node.
func (r *RKE2ConfigReconciler) handleClusterNotInitialized(ctx context.Context, scope *Scope) (res ctrl.Result, reterr error) { //nolint:funlen
	if !scope.HasControlPlaneOwner() {
		scope.Logger.Info("Requeuing because this machine is not a Control Plane machine")

		return ctrl.Result{RequeueAfter: DefaultRequeueAfter}, nil
	}

	if !r.RKE2InitLock.Lock(ctx, scope.Cluster, scope.Machine) {
		scope.Logger.Info("A control plane is already being initialized, requeuing until control plane is ready")

		return ctrl.Result{RequeueAfter: DefaultRequeueAfter}, nil
	}

	defer func() {
		if reterr != nil {
			if !r.RKE2InitLock.Unlock(ctx, scope.Cluster) {
				reterr = kerrors.NewAggregate([]error{reterr, errors.New("failed to unlock the rke2 init lock")})
			}
		}
	}()

	certificates := secret.NewCertificatesForInitialControlPlane()
	if _, found := scope.ControlPlane.Annotations[controlplanev1.LegacyRKE2ControlPlane]; found {
		certificates = secret.NewCertificatesForLegacyControlPlane()
	}

	if err := certificates.LookupOrGenerate(
		ctx,
		r.Client,
		util.ObjectKey(scope.Cluster),
		*metav1.NewControllerRef(scope.Config, bootstrapv1.GroupVersion.WithKind("RKE2Config")),
	); err != nil {
		conditions.Set(scope.Config, metav1.Condition{
			Type:    bootstrapv1.RKE2ConfigCertificatesAvailableCondition,
			Status:  metav1.ConditionFalse,
			Reason:  bootstrapv1.RKE2ConfigCertificatesAvailableInternalErrorReason,
			Message: "Failed to generate or retrieve certificate: check controller log for errors",
		})

		return ctrl.Result{}, err
	}

	conditions.Set(scope.Config, metav1.Condition{
		Type:   bootstrapv1.RKE2ConfigCertificatesAvailableCondition,
		Status: metav1.ConditionTrue,
		Reason: bootstrapv1.RKE2ConfigCertificatesAvailableReason,
	})

	// RKE2 server token must only be generated once, so all nodes join the cluster with the same registration token.
	var token string

	tokenName := bsutil.TokenName(scope.Cluster.Name)

	token, err := r.generateAndStoreToken(ctx, scope, tokenName)
	if err != nil {
		if !apierrors.IsAlreadyExists(err) {
			scope.Logger.Error(err, "unable to generate and store an RKE2 server token")

			return ctrl.Result{}, err
		}

		token, err = r.getRegistrationTokenFromSecretValue(ctx, tokenName, scope.Cluster.Namespace)
		if err != nil {
			scope.Logger.Error(err, "unable to retrieve an RKE2 server token from existing secret")

			return ctrl.Result{}, err
		}
	} else {
		scope.Logger.Info("RKE2 server token generated and stored in Secret!")
	}

	registrationAddress := scope.Cluster.Spec.ControlPlaneEndpoint.Host
	if scope.ControlPlane.Spec.RegistrationMethod == controlplanev1.RegistrationMethodAddress &&
		scope.ControlPlane.Spec.RegistrationAddress != "" {
		registrationAddress = scope.ControlPlane.Spec.RegistrationAddress
	}

	version, err := scope.GetDesiredVersion()
	if err != nil {
		scope.Logger.Error(err, "RKE2 version does not seem to be set")

		return ctrl.Result{}, err
	}

	configStruct, configFiles, err := rke2.GenerateInitControlPlaneConfig(
		rke2.ServerConfigOpts{
			Cluster:              *scope.Cluster,
			ControlPlaneEndpoint: scope.Cluster.Spec.ControlPlaneEndpoint.Host,
			Token:                token,
			ServerURL:            "https://" + net.JoinHostPort(registrationAddress, strconv.Itoa(registrationPort)),
			ServerConfig:         scope.ControlPlane.Spec.ServerConfig,
			AgentConfig:          scope.Config.Spec.AgentConfig,
			Ctx:                  ctx,
			Client:               r.Client,
			Version:              version,
		})
	if err != nil {
		return ctrl.Result{}, err
	}

	var buf bytes.Buffer

	yamlEncoder := yaml.NewEncoder(&buf)
	yamlEncoder.SetIndent(2)

	err = yamlEncoder.Encode(&configStruct) //nolint:gosec // G117: we intentionally serialize EtcdS3AccessKey in ServerConfig
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("unable to marshal config.yaml: %w", err)
	}

	scope.Logger.Info("Server config marshalled successfully")

	initConfigFile := bootstrapv1.File{
		Path:        rke2.DefaultRKE2ConfigLocation,
		Content:     buf.String(),
		Owner:       consts.DefaultFileOwner,
		Permissions: filePermissions,
	}

	yamlEncoder.Close()

	files, err := r.generateFileListIncludingRegistries(ctx, scope, configFiles)
	if err != nil {
		return ctrl.Result{}, err
	}

	manifestFiles, err := generateFilesFromManifestConfig(ctx, r.Client, scope.ControlPlane.Spec.ManifestsConfigMapReference)
	if err != nil {
		manifestCm := scope.ControlPlane.Spec.ManifestsConfigMapReference.Name
		ns := scope.ControlPlane.Spec.ManifestsConfigMapReference.Namespace

		if apierrors.IsNotFound(err) {
			scope.Logger.Error(err, "Manifest ConfigMap referenced!", "namespace", ns, "name", manifestCm)

			return ctrl.Result{}, err
		}

		scope.Logger.Error(err, "Problem when getting Manifest ConfigMap!", "namespace", ns, "name", manifestCm)

		return ctrl.Result{}, err
	}

	files = append(files, manifestFiles...)

	var ntpServers []string
	if scope.Config.Spec.AgentConfig.NTP != nil {
		ntpServers = scope.Config.Spec.AgentConfig.NTP.Servers
	}

	cpinput := &cloudinit.ControlPlaneInput{
		AirGapped:               scope.Config.Spec.AgentConfig.AirGapped,
		AirGappedChecksum:       scope.Config.Spec.AgentConfig.AirGappedChecksum,
		CISEnabled:              scope.Config.Spec.AgentConfig.CISProfile != "",
		PreRKE2Commands:         scope.Config.Spec.PreRKE2Commands,
		PostRKE2Commands:        scope.Config.Spec.PostRKE2Commands,
		ConfigFile:              initConfigFile,
		RKE2Version:             version,
		WriteFiles:              files,
		NTPServers:              ntpServers,
		AdditionalCloudInit:     scope.Config.Spec.AgentConfig.AdditionalUserData.Config,
		AdditionalArbitraryData: scope.Config.Spec.AgentConfig.AdditionalUserData.Data,
		Certificates:            certificates,
	}

	var userData []byte

	switch scope.Config.Spec.AgentConfig.Format {
	case bootstrapv1.Ignition:
		userData, err = ignition.NewInitControlPlane(&ignition.ControlPlaneInput{
			ControlPlaneInput:  cpinput,
			AdditionalIgnition: &scope.Config.Spec.AgentConfig.AdditionalUserData,
		})
	default:
		userData, err = cloudinit.NewInitControlPlane(cpinput)
	}

	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.storeBootstrapData(ctx, scope, userData); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// generateFileListIncludingRegistries generates a list of files to be written to disk on the node
// This list includes a registries.yaml file if the user has provided a PrivateRegistriesConfig
// and the files fields provided in the RKE2Config.
func (r *RKE2ConfigReconciler) generateFileListIncludingRegistries(
	ctx context.Context,
	scope *Scope,
	configFiles []bootstrapv1.File,
) ([]bootstrapv1.File, error) {
	registries, registryFiles, err := rke2.GenerateRegistries(rke2.RegistryScope{
		Registry: scope.Config.Spec.PrivateRegistriesConfig,
		Client:   r.Client,
		Ctx:      ctx,
		Logger:   scope.Logger,
	})
	if err != nil {
		scope.Logger.Error(err, "unable to generate registries.yaml for Init Control Plane node")

		return nil, err
	}

	registriesYAML, err := kubeyaml.Marshal(registries)
	if err != nil {
		scope.Logger.Error(err, "unable to marshall registries.yaml")

		return nil, err
	}

	scope.Logger.V(4).Info("Registries.yaml marshalled successfully")

	initRegistriesFile := bootstrapv1.File{
		Path:        rke2.DefaultRKE2RegistriesLocation,
		Content:     string(registriesYAML),
		Owner:       consts.DefaultFileOwner,
		Permissions: filePermissions,
	}

	additionalFiles := []bootstrapv1.File{}

	for _, file := range scope.Config.Spec.Files {
		if file.ContentFrom != nil {
			if file.ContentFrom.Secret != nil {
				scope.Logger.V(5).Info("File content is coming from a Secret, getting the content...")

				fileContentSecret := &corev1.Secret{}
				namespace := fileSourceNamespace(scope, file.ContentFrom.Secret)

				if err := r.Get(ctx, types.NamespacedName{
					Name:      file.ContentFrom.Secret.Name,
					Namespace: namespace,
				}, fileContentSecret); err != nil {
					return nil, fmt.Errorf("unable to get secret %s/%s: %w", namespace, file.ContentFrom.Secret.Name, err)
				}

				fileContent := fileContentSecret.Data[file.ContentFrom.Secret.Key]
				if fileContent == nil {
					return nil, fmt.Errorf("file content is empty for secret %s/%s, secret key %s",
						namespace, file.ContentFrom.Secret.Name, file.ContentFrom.Secret.Key)
				}

				file.Content = string(fileContent)
				file.ContentFrom = nil
			} else if file.ContentFrom.ConfigMap != nil {
				scope.Logger.V(5).Info("File content is coming from a ConfigMap, getting the content...")

				fileContentConfigMap := &corev1.ConfigMap{}
				namespace := fileSourceNamespace(scope, file.ContentFrom.ConfigMap)

				if err := r.Get(ctx, types.NamespacedName{
					Name:      file.ContentFrom.ConfigMap.Name,
					Namespace: namespace,
				}, fileContentConfigMap); err != nil {
					return nil, fmt.Errorf("unable to get config map %s/%s: %w", namespace, file.ContentFrom.ConfigMap.Name, err)
				}

				fileContent := fileContentConfigMap.Data[file.ContentFrom.ConfigMap.Key]
				if fileContent == "" {
					return nil, fmt.Errorf("file content is empty for config map %s/%s, config map key %s",
						namespace, file.ContentFrom.ConfigMap.Name, file.ContentFrom.ConfigMap.Key)
				}

				file.Content = fileContent
				file.ContentFrom = nil
			}
		}

		additionalFiles = append(additionalFiles, file)
	}

	files := configFiles
	files = append(files, registryFiles...)
	files = append(files, initRegistriesFile)
	files = append(files, additionalFiles...)

	return files, nil
}

// RKE2InitLock is an interface for locking/unlocking Machine Creation as soon as an Init Process for the Control Plane
// has been started.
type RKE2InitLock interface {
	Unlock(ctx context.Context, cluster *clusterv1.Cluster) bool
	Lock(ctx context.Context, cluster *clusterv1.Cluster, machine *clusterv1.Machine) bool
}

// joinControlPlane implements the part of the Reconciler which bootstraps a secondary
// Control Plane machine joining a cluster that is already initialized.
func (r *RKE2ConfigReconciler) joinControlplane(ctx context.Context, scope *Scope) (res ctrl.Result, rerr error) {
	tokenSecret := &corev1.Secret{}

	secretKey := types.NamespacedName{
		Namespace: scope.Cluster.Namespace,
		Name:      scope.Cluster.Name + tokenPrefix,
	}
	if err := r.Get(ctx, secretKey, tokenSecret); err != nil {
		scope.Logger.Error(
			err,
			"Token for already initialized RKE2 Cluster not found", "token-namespace",
			scope.Cluster.Namespace, "token-name",
			scope.Cluster.Name+tokenPrefix)

		return ctrl.Result{}, err
	}

	token := string(tokenSecret.Data["value"])

	scope.Logger.Info("RKE2 server token found in Secret!")

	if len(scope.ControlPlane.Status.AvailableServerIPs) == 0 {
		scope.Logger.Info("No ControlPlane IP Address found for node registration")

		return ctrl.Result{RequeueAfter: DefaultRequeueAfter}, nil
	}

	version, err := scope.GetDesiredVersion()
	if err != nil {
		scope.Logger.Error(err, "RKE2 version does not seem to be set")

		return ctrl.Result{}, err
	}

	registrationAddress := r.joinServers.pick(client.ObjectKeyFromObject(scope.Cluster), scope.ControlPlane.Status.AvailableServerIPs)

	configStruct, configFiles, err := rke2.GenerateJoinControlPlaneConfig(
		rke2.ServerConfigOpts{
			Cluster:              *scope.Cluster,
			Token:                token,
			ControlPlaneEndpoint: scope.Cluster.Spec.ControlPlaneEndpoint.Host,
			ServerURL:            "https://" + net.JoinHostPort(registrationAddress, strconv.Itoa(registrationPort)),
			ServerConfig:         scope.ControlPlane.Spec.ServerConfig,
			AgentConfig:          scope.Config.Spec.AgentConfig,
			Ctx:                  ctx,
			Client:               r.Client,
			Version:              version,
		},
	)
	if err != nil {
		scope.Logger.Error(err, "unable to generate config.yaml for a Secondary Control Plane node")

		return ctrl.Result{}, err
	}

	var buf bytes.Buffer

	yamlEncoder := yaml.NewEncoder(&buf)
	yamlEncoder.SetIndent(2)

	err = yamlEncoder.Encode(&configStruct) //nolint:gosec // G117: we intentionally serialize EtcdS3AccessKey in ServerConfig
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("unable to marshal config.yaml: %w", err)
	}

	scope.Logger.Info("Joining Server config marshalled successfully")

	initConfigFile := bootstrapv1.File{
		Path:        rke2.DefaultRKE2ConfigLocation,
		Content:     buf.String(),
		Owner:       consts.DefaultFileOwner,
		Permissions: filePermissions,
	}

	yamlEncoder.Close()

	files, err := r.generateFileListIncludingRegistries(ctx, scope, configFiles)
	if err != nil {
		return ctrl.Result{}, err
	}

	manifestFiles, err := generateFilesFromManifestConfig(ctx, r.Client, scope.ControlPlane.Spec.ManifestsConfigMapReference)
	if err != nil {
		manifestCm := scope.ControlPlane.Spec.ManifestsConfigMapReference.Name
		ns := scope.ControlPlane.Spec.ManifestsConfigMapReference.Namespace

		if apierrors.IsNotFound(err) {
			scope.Logger.Error(err, "Manifest ConfigMap not found!", "namespace", ns, "name", manifestCm)

			return ctrl.Result{}, err
		}

		scope.Logger.Error(err, "Problem when getting ConfigMap referenced by manifestsConfigMapReference", "namespace", ns, "name", manifestCm)

		return ctrl.Result{}, err
	}

	files = append(files, manifestFiles...)

	var ntpServers []string
	if scope.Config.Spec.AgentConfig.NTP != nil {
		ntpServers = scope.Config.Spec.AgentConfig.NTP.Servers
	}

	cpinput := &cloudinit.ControlPlaneInput{
		AirGapped:               scope.Config.Spec.AgentConfig.AirGapped,
		AirGappedChecksum:       scope.Config.Spec.AgentConfig.AirGappedChecksum,
		CISEnabled:              scope.Config.Spec.AgentConfig.CISProfile != "",
		PreRKE2Commands:         scope.Config.Spec.PreRKE2Commands,
		PostRKE2Commands:        scope.Config.Spec.PostRKE2Commands,
		ConfigFile:              initConfigFile,
		RKE2Version:             version,
		WriteFiles:              files,
		NTPServers:              ntpServers,
		AdditionalCloudInit:     scope.Config.Spec.AgentConfig.AdditionalUserData.Config,
		AdditionalArbitraryData: scope.Config.Spec.AgentConfig.AdditionalUserData.Data,
	}

	var userData []byte

	switch scope.Config.Spec.AgentConfig.Format {
	case bootstrapv1.Ignition:
		userData, err = ignition.NewJoinControlPlane(&ignition.ControlPlaneInput{
			ControlPlaneInput:  cpinput,
			AdditionalIgnition: &scope.Config.Spec.AgentConfig.AdditionalUserData,
		})
	default:
		userData, err = cloudinit.NewJoinControlPlane(cpinput)
	}

	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.storeBootstrapData(ctx, scope, userData); err != nil {
		return ctrl.Result{}, err
	}

	// Set CertificatesAvailable condition for joining control plane nodes.
	// Note: Joining servers don't generate new CA certificates - they retrieve existing
	// cluster CA certificates during the RKE2 join process.
	conditions.Set(scope.Config, metav1.Condition{
		Type:   bootstrapv1.RKE2ConfigCertificatesAvailableCondition,
		Status: metav1.ConditionTrue,
		Reason: bootstrapv1.RKE2ConfigCertificatesAvailableReason,
	})

	return ctrl.Result{}, nil
}

// joinWorker implements the part of the Reconciler which bootstraps a worker node
// after the cluster has been initialized.
func (r *RKE2ConfigReconciler) joinWorker(ctx context.Context, scope *Scope) (res ctrl.Result, rerr error) {
	tokenSecret := &corev1.Secret{}

	secretKey := types.NamespacedName{
		Namespace: scope.Cluster.Namespace,
		Name:      scope.Cluster.Name + tokenPrefix,
	}
	if err := r.Get(ctx, secretKey, tokenSecret); err != nil {
		scope.Logger.Info(
			"Token for already initialized RKE2 Cluster not found",
			"token-namespace",
			scope.Cluster.Namespace,
			"token-name",
			scope.Cluster.Name+tokenPrefix)

		return ctrl.Result{}, err
	}

	token := string(tokenSecret.Data["value"])

	scope.Logger.Info("RKE2 server token found in Secret!")

	if len(scope.ControlPlane.Status.AvailableServerIPs) == 0 {
		scope.Logger.V(1).Info("No ControlPlane IP Address found for node registration")

		return ctrl.Result{RequeueAfter: DefaultRequeueAfter}, nil
	}

	version, err := scope.GetDesiredVersion()
	if err != nil {
		scope.Logger.Error(err, "RKE2 version does not seem to be set")

		return ctrl.Result{}, err
	}

	agentConfig := scope.Config.Spec.AgentConfig.DeepCopy()
	if !hasTaint(agentConfig.NodeTaints, clusterv1.NodeUninitializedTaint) {
		agentConfig.NodeTaints = append(agentConfig.NodeTaints, clusterv1.NodeUninitializedTaint.ToString())
	}

	registrationAddress := r.joinServers.pick(client.ObjectKeyFromObject(scope.Cluster), scope.ControlPlane.Status.AvailableServerIPs)

	configStruct, configFiles, err := rke2.GenerateWorkerConfig(
		rke2.AgentConfigOpts{
			ServerURL:              "https://" + net.JoinHostPort(registrationAddress, strconv.Itoa(registrationPort)),
			Token:                  token,
			AgentConfig:            *agentConfig,
			Ctx:                    ctx,
			Client:                 r.Client,
			CloudProviderName:      scope.ControlPlane.Spec.ServerConfig.CloudProviderName,
			CloudProviderConfigMap: scope.ControlPlane.Spec.ServerConfig.CloudProviderConfigMap,
			Version:                version,
		})
	if err != nil {
		return ctrl.Result{}, err
	}

	var buf bytes.Buffer

	yamlEncoder := yaml.NewEncoder(&buf)
	yamlEncoder.SetIndent(2)

	err = yamlEncoder.Encode(&configStruct)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("unable to marshal config.yaml: %w", err)
	}

	scope.Logger.Info("Joining Worker config marshalled successfully")

	wkJoinConfigFile := bootstrapv1.File{
		Path:        rke2.DefaultRKE2ConfigLocation,
		Content:     buf.String(),
		Owner:       consts.DefaultFileOwner,
		Permissions: filePermissions,
	}

	yamlEncoder.Close()

	files, err := r.generateFileListIncludingRegistries(ctx, scope, configFiles)
	if err != nil {
		return ctrl.Result{}, err
	}

	var ntpServers []string
	if scope.Config.Spec.AgentConfig.NTP != nil {
		ntpServers = scope.Config.Spec.AgentConfig.NTP.Servers
	}

	wkInput := &cloudinit.BaseUserData{
		PreRKE2Commands:         scope.Config.Spec.PreRKE2Commands,
		AirGapped:               scope.Config.Spec.AgentConfig.AirGapped,
		AirGappedChecksum:       scope.Config.Spec.AgentConfig.AirGappedChecksum,
		CISEnabled:              scope.Config.Spec.AgentConfig.CISProfile != "",
		PostRKE2Commands:        scope.Config.Spec.PostRKE2Commands,
		ConfigFile:              wkJoinConfigFile,
		RKE2Version:             version,
		WriteFiles:              files,
		NTPServers:              ntpServers,
		AdditionalCloudInit:     scope.Config.Spec.AgentConfig.AdditionalUserData.Config,
		AdditionalArbitraryData: scope.Config.Spec.AgentConfig.AdditionalUserData.Data,
	}

	var userData []byte

	switch scope.Config.Spec.AgentConfig.Format {
	case bootstrapv1.Ignition:
		userData, err = ignition.NewJoinWorker(&ignition.JoinWorkerInput{
			BaseUserData:       wkInput,
			AdditionalIgnition: &scope.Config.Spec.AgentConfig.AdditionalUserData,
		})
	default:
		userData, err = cloudinit.NewJoinWorker(wkInput)
	}

	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.storeBootstrapData(ctx, scope, userData); err != nil {
		return ctrl.Result{}, err
	}

	// Set CertificatesAvailable condition for joining worker nodes.
	// Note: Worker nodes (RKE2 agents) don't manage CA certificates - they only need
	// the registration token to join the cluster. RKE2 handles agent certificates internally.
	conditions.Set(scope.Config, metav1.Condition{
		Type:   bootstrapv1.RKE2ConfigCertificatesAvailableCondition,
		Status: metav1.ConditionTrue,
		Reason: bootstrapv1.RKE2ConfigCertificatesAvailableReason,
	})

	return ctrl.Result{}, nil
}

// getRegistrationTokenFromSecretValue retrieves the registration token from an existing secret's value.
func (r *RKE2ConfigReconciler) getRegistrationTokenFromSecretValue(ctx context.Context, name, namespace string) (string, error) {
	tokenSecret := &corev1.Secret{}
	secretKey := types.NamespacedName{
		Name:      name,
		Namespace: namespace,
	}

	err := r.Get(ctx, secretKey, tokenSecret)
	if err != nil {
		return "", fmt.Errorf("could not retrieve secret %s/%s: %w", namespace, name, err)
	}

	return string(tokenSecret.Data["value"]), nil
}

// generateAndStoreToken generates a random token with 16 characters then stores it in a Secret in the API.
func (r *RKE2ConfigReconciler) generateAndStoreToken(ctx context.Context, scope *Scope, name string) (string, error) {
	token, err := bsutil.Random(defaultTokenLength)
	if err != nil {
		return "", err
	}

	scope.Logger = scope.Logger.WithValues("cluster-name", scope.Cluster.Name)

	secret := &corev1.Secret{
		Name:      name,
		Namespace: scope.Config.Namespace,
		Labels: map[string]string{
			clusterv1.ClusterNameLabel: scope.Cluster.Name,
		},
		OwnerReferences: []metav1.OwnerReference{
			{
				APIVersion: scope.Cluster.APIVersion,
				Kind:       scope.Cluster.Kind,
				Name:       scope.Cluster.Name,
				UID:        scope.Cluster.UID,
				Controller: new(true),
			},
		},
		Data: map[string][]byte{
			"value": []byte(token),
		},
		Type: clusterv1.ClusterSecretType,
	}

	if err := r.createSecretFromObject(ctx, *secret, scope.Logger, "token", *scope.Config); err != nil {
		return "", err
	}

	return token, nil
}

// storeBootstrapData creates a new secret with the data passed in as input,
// sets the reference in the configuration status and ready to true.
func (r *RKE2ConfigReconciler) storeBootstrapData(ctx context.Context, scope *Scope, data []byte) error {
	if scope.Config.Spec.GzipUserData != nil && *scope.Config.Spec.GzipUserData {
		var buf bytes.Buffer

		gz := gzip.NewWriter(&buf)

		if _, err := gz.Write(data); err != nil {
			return err
		}

		if err := gz.Close(); err != nil {
			return err
		}

		if scope.Config.Spec.AgentConfig.Format == bootstrapv1.Ignition {
			res, err := butane.EncapsulateGzippedConfig(buf.Bytes())
			if err != nil {
				return err
			}

			data = res
		} else {
			data = buf.Bytes()
		}
	}

	secret := &corev1.Secret{
		Name:      scope.Config.Name,
		Namespace: scope.Config.Namespace,
		Labels: map[string]string{
			clusterv1.ClusterNameLabel: scope.Cluster.Name,
		},
		OwnerReferences: []metav1.OwnerReference{
			{
				APIVersion: scope.Config.APIVersion,
				Kind:       scope.Config.Kind,
				Name:       scope.Config.Name,
				UID:        scope.Config.UID,
				Controller: new(true),
			},
		},
		Data: map[string][]byte{
			"value":  data,
			"format": []byte(scope.Config.Spec.AgentConfig.Format),
		},
		Type: clusterv1.ClusterSecretType,
	}

	if err := r.createOrUpdateSecretFromObject(ctx, *secret, scope.Logger, "bootstrap data", *scope.Config); err != nil {
		return err
	}

	scope.Config.Status.DataSecretName = new(secret.Name)
	scope.Config.Status.Initialization.DataSecretCreated = new(true)

	conditions.Set(scope.Config, metav1.Condition{
		Type:   bootstrapv1.RKE2ConfigDataSecretAvailableCondition,
		Status: metav1.ConditionTrue,
		Reason: bootstrapv1.RKE2ConfigDataSecretAvailableReason,
	})

	return nil
}

// fileSourceNamespace returns the namespace for the given file source reference.
func fileSourceNamespace(scope *Scope, ref *bootstrapv1.FileSourceRef) string {
	if ref.Namespace != "" {
		return ref.Namespace
	}

	return scope.Config.Namespace
}

// createSecretFromObject tries to create the given secret in the API, if that secret exists it will return an error.
func (r *RKE2ConfigReconciler) createSecretFromObject(
	ctx context.Context,
	secret corev1.Secret,
	logger logr.Logger,
	secretType string,
	config bootstrapv1.RKE2Config,
) (reterr error) {
	if err := r.Create(ctx, &secret); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("failed to create %s secret for %s: %s/%s: %w", secretType, config.Kind, config.Name, config.Namespace, err)
		}

		logger.Info("Secret already exists, won't update it",
			"secret-type", secretType,
			"secret-ref", secret.Namespace+"/"+secret.Name,
			"RKE2Config", config.Name)

		return err
	}

	return
}

// createOrUpdateSecret tries to create the given secret in the API, if that secret exists it will update it.
func (r *RKE2ConfigReconciler) createOrUpdateSecretFromObject(
	ctx context.Context,
	secret corev1.Secret,
	logger logr.Logger,
	secretType string,
	config bootstrapv1.RKE2Config,
) (reterr error) {
	if err := r.Create(ctx, &secret); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("failed to create %s secret for %s: %s/%s: %w", secretType, config.Kind, config.Name, config.Namespace, err)
		}

		logger.Info("Secret for already exists, updating",
			"secret-type", secretType,
			"secret-ref", secret.Namespace+"/"+secret.Name,
			"RKE2Config", config.Name)

		if err := r.Update(ctx, &secret); err != nil {
			return fmt.Errorf("failed to update %s secret for %s: %s/%s: %w", secretType, config.Kind, config.Namespace, config.Name, err)
		}
	}

	return
}

func generateFilesFromManifestConfig(
	ctx context.Context,
	cl client.Client,
	manifestConfigMap corev1.ObjectReference,
) (files []bootstrapv1.File, err error) {
	if (manifestConfigMap == corev1.ObjectReference{}) {
		return []bootstrapv1.File{}, nil
	}

	manifestSec := &corev1.ConfigMap{}

	err = cl.Get(ctx, types.NamespacedName{
		Namespace: manifestConfigMap.Namespace,
		Name:      manifestConfigMap.Name,
	}, manifestSec)
	if err != nil {
		return
	}

	for filename, content := range manifestSec.Data {
		files = append(files, bootstrapv1.File{
			Path:    DefaultManifestDirectory + "/" + filename,
			Content: content,
		})
	}

	return
}

func (r *RKE2ConfigReconciler) reconcileWorkerNodeAnnotations(ctx context.Context, scope *Scope) (ctrl.Result, error) {
	if !scope.Cluster.DeletionTimestamp.IsZero() || !scope.Machine.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	if !scope.Machine.Status.NodeRef.IsDefined() {
		// Machine watch re-enqueues once NodeRef is populated.
		scope.Logger.V(1).Info("Waiting for Machine status.nodeRef to be set before applying node annotations")

		return ctrl.Result{}, nil
	}

	if r.ClusterCache == nil {
		return ctrl.Result{}, errors.New("cluster cache is not configured")
	}

	workloadClient, err := r.ClusterCache.GetClient(ctx, util.ObjectKey(scope.Cluster))
	if err != nil {
		if errors.Is(err, clustercache.ErrClusterNotConnected) {
			scope.Logger.V(1).Info("Workload cluster is not connected yet, requeuing node annotation reconciliation", "error", err)

			return ctrl.Result{RequeueAfter: DefaultRequeueAfter}, nil
		}

		return ctrl.Result{}, fmt.Errorf("getting workload cluster client: %w", err)
	}

	nodeName := scope.Machine.Status.NodeRef.Name
	node := &corev1.Node{}

	if err := workloadClient.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
		if apierrors.IsNotFound(err) {
			scope.Logger.V(1).Info("Workload node not found yet, requeuing node annotation reconciliation", "node", nodeName)

			return ctrl.Result{RequeueAfter: DefaultRequeueAfter}, nil
		}

		return ctrl.Result{}, fmt.Errorf("getting workload node %s: %w", nodeName, err)
	}

	machineName, ok := node.Annotations[clusterv1.MachineAnnotation]
	if !ok {
		scope.Logger.V(1).Info("Workload node is missing machine annotation, requeuing", "node", nodeName, "annotation", clusterv1.MachineAnnotation)

		return ctrl.Result{RequeueAfter: DefaultRequeueAfter}, nil
	}

	if machineName != scope.Machine.Name {
		scope.Logger.Info("Skipping node annotation patch because node belongs to a different machine",
			"node", nodeName, "nodeMachine", machineName, "machine", scope.Machine.Name)

		return ctrl.Result{}, nil
	}

	if hasAllAnnotations(node.Annotations, scope.Config.Spec.AgentConfig.NodeAnnotations) {
		return ctrl.Result{}, nil
	}

	patchHelper, err := patch.NewHelper(node, workloadClient)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("creating patch helper for workload node %s: %w", nodeName, err)
	}

	annotations.AddAnnotations(node, scope.Config.Spec.AgentConfig.NodeAnnotations)

	if err := patchHelper.Patch(ctx, node); err != nil {
		return ctrl.Result{}, fmt.Errorf("patching annotations on workload node %s: %w", nodeName, err)
	}

	scope.Logger.Info("Patched node annotations on worker node", "node", nodeName)

	return ctrl.Result{}, nil
}

func hasAllAnnotations(existing, desired map[string]string) bool {
	for k, v := range desired {
		if actual, ok := existing[k]; !ok || actual != v {
			return false
		}
	}

	return true
}

func hasTaint(taints []string, target corev1.Taint) bool {
	for _, taint := range taints {
		keyValue, effect, _ := strings.Cut(taint, ":")
		key, _, _ := strings.Cut(keyValue, "=")

		parsed := corev1.Taint{Key: key, Effect: corev1.TaintEffect(effect)}
		if parsed.MatchTaint(&target) {
			return true
		}
	}

	return false
}

type roundRobin struct {
	mu   sync.Mutex
	next map[client.ObjectKey]int
}

func (rr *roundRobin) pick(cluster client.ObjectKey, addresses []string) string {
	rr.mu.Lock()
	defer rr.mu.Unlock()

	if rr.next == nil {
		rr.next = map[client.ObjectKey]int{}
	}

	i := rr.next[cluster] % len(addresses)
	rr.next[cluster] = i + 1

	return addresses[i]
}
