//
// Copyright (c) 2019-2026 Red Hat, Inc.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//

package controllers

import (
	"context"
	"errors"
	"fmt"
	"time"

	openshellv1 "github.com/NVIDIA/OpenShell/sdk/go/openshell/v1"
	dw "github.com/devfile/api/v2/pkg/apis/workspaces/v1alpha2"
	devfilevalidation "github.com/devfile/api/v2/pkg/validation"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	controllerv1alpha1 "github.com/devfile/devworkspace-operator/apis/controller/v1alpha1"
	"github.com/devfile/devworkspace-operator/controllers/workspace/metrics"
	"github.com/devfile/devworkspace-operator/pkg/common"
	"github.com/devfile/devworkspace-operator/pkg/conditions"
	wkspConfig "github.com/devfile/devworkspace-operator/pkg/config"
	"github.com/devfile/devworkspace-operator/pkg/constants"
	"github.com/devfile/devworkspace-operator/pkg/dwerrors"
	"github.com/devfile/devworkspace-operator/pkg/httpfactory"
	"github.com/devfile/devworkspace-operator/pkg/library/flatten"
	"github.com/devfile/devworkspace-operator/pkg/library/projects"
	"github.com/devfile/devworkspace-operator/pkg/openshell"
)

const (
	// openShellProgressRequeueInterval is how long to wait before looking at a
	// sandbox that is changing phase again.
	openShellProgressRequeueInterval = 5 * time.Second
	// openShellRunningRequeueInterval is how often a running sandbox is looked
	// at again. The gateway is not watched, so this is how drift is noticed.
	openShellRunningRequeueInterval = time.Minute
	// openShellRetryRequeueInterval is how long to wait after a gateway error
	// that may go away on its own.
	openShellRetryRequeueInterval = 10 * time.Second
	// openShellFinalizeRetryRequeueInterval is how long to wait before trying
	// again to delete a sandbox that could not be deleted.
	openShellFinalizeRetryRequeueInterval = 30 * time.Second

	// openShellCreatedByLabel marks the OpenShell workspaces the operator
	// created.
	openShellCreatedByLabel = "app.kubernetes.io/created-by"
	// openShellNamespaceLabel is the sandbox label that holds the namespace of
	// the DevWorkspace the sandbox belongs to.
	openShellNamespaceLabel = "controller.devfile.io/devworkspace_namespace"

	openShellExperimentalMessage  = "the openshell workload kind is experimental; set enableExperimentalFeatures in the DevWorkspaceOperatorConfig"
	openShellNotConfiguredMessage = "no OpenShell gateway is configured in the global DevWorkspaceOperatorConfig"
)

// isOpenShellWorkload returns true when the DevWorkspace asks to run as an
// OpenShell sandbox.
func isOpenShellWorkload(workspace *common.DevWorkspaceWithConfig) bool {
	return workspace.Spec.Template.Attributes.GetString(constants.WorkloadKindAttribute, nil) == constants.WorkloadKindOpenShell
}

// reconcileOpenShell is the whole reconcile of a DevWorkspace with the
// openshell workload kind, once it has an ID and is not being deleted. It
// creates no Kubernetes workload: the sandbox is created, started and stopped
// through the OpenShell Gateway, and its spec is fixed when it is created.
func (r *DevWorkspaceReconciler) reconcileOpenShell(ctx context.Context, workspace *common.DevWorkspaceWithConfig, reqLogger logr.Logger, reconcileStatus *currentStatus) (reconcileResult reconcile.Result, err error) {
	// Stop failed workspaces, as is done for Deployment-based ones.
	if workspace.Status.Phase == devworkspacePhaseFailing && workspace.Spec.Started {
		patch := []byte(`{"spec":{"started": false}}`)
		if err := r.Client.Patch(ctx, workspace.DevWorkspace, client.RawPatch(types.MergePatchType, patch)); err != nil {
			return reconcile.Result{}, err
		}
		return reconcile.Result{Requeue: true}, nil
	}

	if !wkspConfig.ExperimentalFeaturesEnabled() {
		return r.failOpenShellBeforeStart(workspace, openShellExperimentalMessage, metrics.ReasonBadRequest, reqLogger, reconcileStatus)
	}

	gateway, err := r.openShellClient(ctx)
	if err != nil {
		if errors.Is(err, openshell.ErrNotConfigured) {
			return r.failOpenShellBeforeStart(workspace, openShellNotConfiguredMessage, metrics.ReasonBadRequest, reqLogger, reconcileStatus)
		}
		msg := fmt.Sprintf("failed to set up the OpenShell gateway client: %s", err)
		return r.failOpenShellBeforeStart(workspace, msg, metrics.ReasonInfrastructureFailure, reqLogger, reconcileStatus)
	}

	if !workspace.Spec.Started {
		r.removeStartedAtFromCluster(ctx, workspace, reqLogger)
		return r.stopOpenShell(ctx, workspace, gateway, reqLogger, reconcileStatus)
	}

	// If this is the first reconcile for a starting workspace, mark it as starting now, the same way
	// and for the same reason as for Deployment-based workspaces.
	if workspace.Status.Phase != dw.DevWorkspaceStatusStarting && workspace.Status.Phase != dw.DevWorkspaceStatusRunning {
		workspace.Status.Phase = dw.DevWorkspaceStatusStarting
		workspace.Status.Message = "Initializing DevWorkspace"
		workspace.Status.Conditions = []dw.DevWorkspaceCondition{
			{
				Type:               conditions.Started,
				Status:             corev1.ConditionTrue,
				LastTransitionTime: metav1.Time{Time: clock.Now()},
				Message:            "DevWorkspace is starting",
			},
		}
		err = r.Status().Update(ctx, workspace.DevWorkspace)
		if err == nil {
			metrics.WorkspaceStarted(workspace, reqLogger)
		}
		return reconcile.Result{}, err
	}

	reconcileStatus.phase = dw.DevWorkspaceStatusStarting
	reconcileStatus.setConditionTrue(conditions.Started, "DevWorkspace is starting")
	clusterWorkspace := &common.DevWorkspaceWithConfig{}
	clusterWorkspace.DevWorkspace = workspace.DevWorkspace.DeepCopy()
	clusterWorkspace.Config = workspace.Config

	defer func() {
		// Only check for a timeout when the reconcile itself did not fail, so that its error is kept.
		if err == nil {
			if timeoutErr := checkForStartTimeout(clusterWorkspace); timeoutErr != nil {
				reconcileResult = r.failWorkspace(workspace, timeoutErr.Error(), metrics.ReasonInfrastructureFailure, reqLogger, reconcileStatus)
			}
		}
		if reconcileStatus.phase == dw.DevWorkspaceStatusRunning {
			// Deferred so that it runs after the status and metrics are updated, as the
			// started and running metrics are not updated once this annotation exists.
			defer r.syncStartedAtToCluster(ctx, clusterWorkspace, reqLogger)
		}
		reconcileResult, err = r.updateWorkspaceStatus(clusterWorkspace, reqLogger, reconcileStatus, reconcileResult, err)
	}()

	flattenHelpers := flatten.ResolverTools{
		WorkspaceNamespace:          workspace.Namespace,
		Context:                     ctx,
		K8sClient:                   r.Client,
		HttpClient:                  httpfactory.HttpFactory.GetHttpClient(ctx, workspace.Config.Routing),
		DefaultResourceRequirements: workspace.Config.Workspace.DefaultContainerResources,
	}
	template, variableWarnings, err := flatten.ResolveDevWorkspace(workspace.Spec.Template.DeepCopy(), workspace.Spec.Contributions, flattenHelpers)
	if err != nil {
		return r.failWorkspace(workspace, fmt.Sprintf("Error processing devfile: %s", err), metrics.ReasonBadRequest, reqLogger, reconcileStatus), nil
	}
	if variableWarnings != nil {
		reconcileStatus.addWarning(flatten.FormatVariablesWarning(variableWarnings))
	}
	reconcileStatus.setConditionTrue(conditions.DevWorkspaceResolved, "Resolved plugins and parents from DevWorkspace")

	if template.Components != nil {
		if componentErrors := devfilevalidation.ValidateComponents(template.Components); componentErrors != nil {
			return r.failWorkspace(workspace, componentErrors.Error(), metrics.ReasonBadRequest, reqLogger, reconcileStatus), nil
		}
	}
	if err := projects.ValidateAllProjects(template); err != nil {
		return r.failWorkspace(workspace, fmt.Sprintf("Invalid devfile: %s", err), metrics.ReasonBadRequest, reqLogger, reconcileStatus), nil
	}

	request, err := openshell.ToSandboxRequest(template, openShellRuntimeClassName(template, workspace.Config))
	if err != nil {
		// Every mapping error is a property of the devfile, whether or not it wraps ErrUnsupportedDevfile.
		return r.failWorkspace(workspace, err.Error(), metrics.ReasonBadRequest, reqLogger, reconcileStatus), nil
	}
	for _, dropped := range request.Dropped {
		reconcileStatus.addWarning(fmt.Sprintf("Devfile field %s is ignored by the openshell workload kind", dropped))
	}

	// Projects are cloned by the sandbox's own command. This only matters when the sandbox is
	// created, but it is done every time so that the warnings stay on the status.
	command, skippedProjects := openshell.WithProjectClone(request.Spec.Command, template.Projects)
	request.Spec.Command = command
	for _, skipped := range skippedProjects {
		reconcileStatus.addWarning(fmt.Sprintf("Not cloned into the OpenShell sandbox: %s", skipped))
	}

	// Record the names before anything is created, so that the sandbox can always be found and deleted.
	sandboxWorkspace, sandboxName := workspace.Namespace, openshell.SandboxName(workspace.Status.DevWorkspaceId)
	if recordOpenShellNames(clusterWorkspace, sandboxWorkspace, sandboxName) {
		if err := r.Update(ctx, clusterWorkspace.DevWorkspace); err != nil {
			if k8sErrors.IsConflict(err) {
				return reconcile.Result{Requeue: true}, nil
			}
			return reconcile.Result{}, err
		}
		return reconcile.Result{Requeue: true}, nil
	}

	if err := ensureOpenShellWorkspace(ctx, gateway, sandboxWorkspace); err != nil {
		return r.handleOpenShellStartError(workspace, err, reqLogger, reconcileStatus)
	}

	sandbox, created, err := ensureOpenShellSandbox(ctx, gateway, workspace, request)
	if err != nil {
		return r.handleOpenShellStartError(workspace, err, reqLogger, reconcileStatus)
	}
	if created {
		reqLogger.Info("Created OpenShell sandbox", "openshellWorkspace", sandboxWorkspace, "sandbox", sandboxName)
	}

	mainEndpoint := openShellMainEndpoint(template)
	if created && mainEndpoint != "" {
		// The URLs of the exposed services are only returned when the sandbox is created.
		if url := sandbox.ServiceURLs[mainEndpoint]; url != "" {
			clusterWorkspace.Status.MainUrl = url
		}
	}

	switch sandbox.Status.Phase {
	case openshellv1.SandboxStopped:
		reqLogger.Info("Starting OpenShell sandbox", "sandboxPhase", sandbox.Status.Phase)
		sandbox, err = gateway.Sandboxes().Start(ctx, sandboxWorkspace, sandboxName)
		if err == nil && sandbox == nil {
			err = fmt.Errorf("the OpenShell gateway returned no sandbox")
		}
		if err != nil {
			return r.handleOpenShellStartError(workspace, mapOpenShellError(err, "Failed to start the OpenShell sandbox"), reqLogger, reconcileStatus)
		}
	}

	switch phase := sandbox.Status.Phase; phase {
	case openshellv1.SandboxReady:
		if !created {
			mainURL, warning, err := openShellMainURL(ctx, gateway, sandboxWorkspace, sandboxName, mainEndpoint)
			if err != nil {
				return r.handleOpenShellStartError(workspace, err, reqLogger, reconcileStatus)
			}
			if warning != "" {
				reconcileStatus.addWarning(warning)
			}
			clusterWorkspace.Status.MainUrl = mainURL
		}
		reconcileStatus.setConditionTrue(conditions.SandboxReady, "OpenShell sandbox is ready")
		reconcileStatus.setConditionTrue(dw.DevWorkspaceReady, "")
		reconcileStatus.phase = dw.DevWorkspaceStatusRunning
		return reconcile.Result{RequeueAfter: openShellRunningRequeueInterval}, nil

	case openshellv1.SandboxProvisioning, openshellv1.SandboxStarting,
		openshellv1.SandboxStopped, openshellv1.SandboxStopping:
		reconcileStatus.setConditionFalse(conditions.SandboxReady, fmt.Sprintf("Waiting for the OpenShell sandbox: %s", phase))
		return reconcile.Result{RequeueAfter: openShellProgressRequeueInterval}, nil

	case openshellv1.SandboxError:
		msg := fmt.Sprintf("OpenShell sandbox failed: %s", openShellSandboxFailureMessage(sandbox))
		return r.failWorkspace(workspace, msg, metrics.ReasonBadRequest, reqLogger, reconcileStatus), nil

	case openshellv1.SandboxCompleted:
		msg := "sandbox process exited"
		if sandbox.Status.ExitCode != nil {
			msg = fmt.Sprintf("%s with exit code %d", msg, *sandbox.Status.ExitCode)
		}
		return r.failWorkspace(workspace, msg, metrics.ReasonBadRequest, reqLogger, reconcileStatus), nil

	default:
		// Deleting, Unknown, and any phase a newer gateway may report.
		reconcileStatus.addWarning(fmt.Sprintf("OpenShell sandbox is in phase %q", phase))
		reconcileStatus.setConditionFalse(conditions.SandboxReady, fmt.Sprintf("Waiting for the OpenShell sandbox: %s", phase))
		return reconcile.Result{RequeueAfter: openShellProgressRequeueInterval}, nil
	}
}

// openShellClient returns the gateway client for the gateway in the global
// operator configuration.
//
// Tokens for the gateway are requested from the OIDC issuer with an HTTP client
// built from the global routing configuration, so the issuer is verified
// against the CA bundle in routing.tlsCertificateConfigmapRef and reached
// through the configured proxy. Like the gateway itself, this is taken from the
// global configuration only: a configuration that a workspace references
// cannot add certificate authorities for the issuer.
func (r *DevWorkspaceReconciler) openShellClient(ctx context.Context) (openshellv1.ClientInterface, error) {
	if r.OpenShell == nil {
		return nil, openshell.ErrNotConfigured
	}
	globalConfig := wkspConfig.GetGlobalConfig()
	issuerHTTPClient := httpfactory.HttpFactory.GetHttpClient(ctx, globalConfig.Routing)
	gateway, err := r.OpenShell.Get(ctx, globalConfig.OpenShell, issuerHTTPClient)
	if err != nil {
		return nil, err
	}
	if gateway == nil {
		return nil, openshell.ErrNotConfigured
	}
	return gateway, nil
}

// failOpenShellBeforeStart fails a workspace for a reason found before
// anything is looked at on the gateway, and writes the status immediately. A
// started workspace goes through the usual failing phase and is then stopped;
// one that is not started has nothing to stop and is marked failed directly.
func (r *DevWorkspaceReconciler) failOpenShellBeforeStart(workspace *common.DevWorkspaceWithConfig, msg string, reason metrics.FailureReason, logger logr.Logger, status *currentStatus) (reconcile.Result, error) {
	result := r.failWorkspace(workspace, msg, reason, logger, status)
	if !workspace.Spec.Started {
		status.phase = dw.DevWorkspaceStatusFailed
		status.setConditionFalse(conditions.Started, "Workspace stopped due to error")
	}
	return r.updateWorkspaceStatus(workspace, logger, status, result, nil)
}

// handleOpenShellStartError turns an error from the gateway into the result of
// a reconcile of a starting workspace.
func (r *DevWorkspaceReconciler) handleOpenShellStartError(workspace *common.DevWorkspaceWithConfig, err error, logger logr.Logger, status *currentStatus) (reconcile.Result, error) {
	switch gatewayErr := err.(type) {
	case *dwerrors.RetryError:
		logger.Info(gatewayErr.Error())
		status.setConditionFalse(conditions.SandboxReady, gatewayErr.Error())
		return reconcile.Result{RequeueAfter: gatewayErr.RequeueAfter}, nil
	case *dwerrors.FailError:
		return r.failWorkspace(workspace, gatewayErr.Error(), metrics.ReasonInfrastructureFailure, logger, status), nil
	default:
		return reconcile.Result{}, err
	}
}

// stopOpenShell stops the sandbox of a workspace that is not started. The
// sandbox and the data under SandboxProjectsRoot are kept.
func (r *DevWorkspaceReconciler) stopOpenShell(ctx context.Context, workspace *common.DevWorkspaceWithConfig, gateway openshellv1.ClientInterface, logger logr.Logger, reconcileStatus *currentStatus) (reconcile.Result, error) {
	status := currentStatus{phase: dw.DevWorkspaceStatusStopping}
	status.warningConditions = reconcileStatus.warningConditions
	// Keep the failure of a workspace that is stopped because it failed.
	failed := workspace.Status.Phase == devworkspacePhaseFailing || workspace.Status.Phase == dw.DevWorkspaceStatusFailed
	if failed {
		status.phase = workspace.Status.Phase
		if failedCondition := conditions.GetConditionByType(workspace.Status.Conditions, dw.DevWorkspaceFailedStart); failedCondition != nil {
			status.setCondition(dw.DevWorkspaceFailedStart, *failedCondition)
		}
	}

	stopped, err := r.doStopOpenShell(ctx, workspace, gateway, logger)
	if err != nil {
		switch gatewayErr := err.(type) {
		case *dwerrors.RetryError:
			logger.Info(gatewayErr.Error())
			status.addWarning(gatewayErr.Error())
			return r.updateWorkspaceStatus(workspace, logger, &status, reconcile.Result{RequeueAfter: gatewayErr.RequeueAfter}, nil)
		case *dwerrors.FailError:
			// The sandbox may still be running, and the status has to say so.
			logger.Info(gatewayErr.Error())
			status.phase = dw.DevWorkspaceStatusFailed
			status.setConditionTrueWithReason(dw.DevWorkspaceFailedStart, gatewayErr.Error(), string(metrics.ReasonInfrastructureFailure))
			status.setConditionFalse(conditions.Started, "Workspace stopped due to error")
			return r.updateWorkspaceStatus(workspace, logger, &status, reconcile.Result{}, nil)
		default:
			return reconcile.Result{}, err
		}
	}

	if !stopped {
		return r.updateWorkspaceStatus(workspace, logger, &status, reconcile.Result{RequeueAfter: openShellProgressRequeueInterval}, nil)
	}
	if failed {
		status.phase = dw.DevWorkspaceStatusFailed
		status.setConditionFalse(conditions.Started, "Workspace stopped due to error")
	} else {
		status.phase = dw.DevWorkspaceStatusStopped
		status.setConditionFalse(conditions.Started, "Workspace is stopped")
	}
	if stoppedBy, ok := workspace.Annotations[constants.DevWorkspaceStopReasonAnnotation]; ok {
		logger.Info("Workspace stopped with reason", "stopped-by", stoppedBy)
	}
	return r.updateWorkspaceStatus(workspace, logger, &status, reconcile.Result{}, nil)
}

// doStopOpenShell asks the gateway to stop the workspace's sandbox and reports
// whether it is stopped. Errors are those of mapOpenShellError.
func (r *DevWorkspaceReconciler) doStopOpenShell(ctx context.Context, workspace *common.DevWorkspaceWithConfig, gateway openshellv1.ClientInterface, logger logr.Logger) (stopped bool, err error) {
	sandboxWorkspace, sandboxName, recorded := openShellSandboxNames(workspace, logger)
	if !recorded {
		// The names are recorded before a sandbox is created, so there is none.
		return true, nil
	}

	sandbox, err := gateway.Sandboxes().Get(ctx, sandboxWorkspace, sandboxName)
	if err != nil {
		if openshellv1.IsNotFound(err) {
			return true, nil
		}
		return false, mapOpenShellError(err, "Failed to get the OpenShell sandbox")
	}
	if sandbox == nil {
		return false, fmt.Errorf("the OpenShell gateway returned no sandbox")
	}

	switch phase := sandbox.Status.Phase; phase {
	case openshellv1.SandboxReady, openshellv1.SandboxProvisioning, openshellv1.SandboxStarting,
		openshellv1.SandboxError, openshellv1.SandboxCompleted:
		logger.Info("Stopping OpenShell sandbox", "sandboxPhase", phase)
		stoppedSandbox, err := gateway.Sandboxes().Stop(ctx, sandboxWorkspace, sandboxName)
		if err != nil {
			if openshellv1.IsNotFound(err) {
				return true, nil
			}
			terminal := phase == openshellv1.SandboxError || phase == openshellv1.SandboxCompleted
			if terminal && openshellv1.IsConflict(err) {
				// Nothing is running in a sandbox that failed or exited, so a gateway
				// that refuses to stop it leaves nothing to wait for.
				logger.Info("The OpenShell gateway refused to stop a sandbox that is not running; treating it as stopped",
					"sandboxPhase", phase, "error", err.Error())
				return true, nil
			}
			return false, mapOpenShellError(err, "Failed to stop the OpenShell sandbox")
		}
		if stoppedSandbox == nil {
			return false, nil
		}
		sandbox = stoppedSandbox
	}

	switch sandbox.Status.Phase {
	case openshellv1.SandboxStopped:
		return true, nil
	default:
		return false, nil
	}
}

// openShellSandboxNames returns the OpenShell workspace and sandbox of a
// DevWorkspace, and whether they were recorded on it, which happens before a
// sandbox is created.
//
// The names are fixed: the DevWorkspace's namespace, and the name
// openshell.SandboxName derives from its ID. The annotations record them but are not trusted for their value, because whoever
// can edit the DevWorkspace can edit them, and a different value would point
// the operator at somebody else's sandbox.
func openShellSandboxNames(workspace *common.DevWorkspaceWithConfig, logger logr.Logger) (sandboxWorkspace, sandboxName string, recorded bool) {
	sandboxWorkspace, sandboxName = workspace.Namespace, openshell.SandboxName(workspace.Status.DevWorkspaceId)
	recordedWorkspace, hasWorkspace := workspace.Annotations[constants.OpenShellWorkspaceAnnotation]
	recordedSandbox, hasSandbox := workspace.Annotations[constants.OpenShellSandboxAnnotation]
	if !hasWorkspace || !hasSandbox || workspace.Status.DevWorkspaceId == "" {
		return sandboxWorkspace, sandboxName, false
	}
	if recordedWorkspace != sandboxWorkspace || recordedSandbox != sandboxName {
		logger.Info("Ignoring OpenShell annotations that do not name this DevWorkspace's own sandbox",
			constants.OpenShellWorkspaceAnnotation, recordedWorkspace, constants.OpenShellSandboxAnnotation, recordedSandbox,
			"openshellWorkspace", sandboxWorkspace, "sandbox", sandboxName)
	}
	return sandboxWorkspace, sandboxName, true
}

// recordOpenShellNames puts the cleanup finalizer and the two name annotations
// on the workspace, and removes the reason the workspace was last stopped for.
// It returns true when the object changed and has to be updated.
func recordOpenShellNames(workspace *common.DevWorkspaceWithConfig, sandboxWorkspace, sandboxName string) (changed bool) {
	if !controllerutil.ContainsFinalizer(workspace, constants.OpenShellCleanupFinalizer) {
		controllerutil.AddFinalizer(workspace, constants.OpenShellCleanupFinalizer)
		changed = true
	}
	if workspace.Annotations == nil {
		workspace.Annotations = map[string]string{}
	}
	if workspace.Annotations[constants.OpenShellWorkspaceAnnotation] != sandboxWorkspace {
		workspace.Annotations[constants.OpenShellWorkspaceAnnotation] = sandboxWorkspace
		changed = true
	}
	if workspace.Annotations[constants.OpenShellSandboxAnnotation] != sandboxName {
		workspace.Annotations[constants.OpenShellSandboxAnnotation] = sandboxName
		changed = true
	}
	if _, ok := workspace.Annotations[constants.DevWorkspaceStopReasonAnnotation]; ok {
		delete(workspace.Annotations, constants.DevWorkspaceStopReasonAnnotation)
		changed = true
	}
	return changed
}

// ensureOpenShellWorkspace creates the OpenShell workspace when it does not
// exist. It is never deleted. Errors are those of mapOpenShellError.
func ensureOpenShellWorkspace(ctx context.Context, gateway openshellv1.ClientInterface, name string) error {
	_, err := gateway.Workspaces().Get(ctx, name)
	if err == nil {
		return nil
	}
	if !openshellv1.IsNotFound(err) {
		return mapOpenShellError(err, fmt.Sprintf("Failed to get OpenShell workspace %s", name))
	}

	labels := map[string]string{openShellCreatedByLabel: "devworkspace-operator"}
	if _, err := gateway.Workspaces().Create(ctx, name, labels); err != nil && !openshellv1.IsAlreadyExists(err) {
		if openshellv1.IsPermissionDenied(err) {
			return &dwerrors.FailError{
				Err:     err,
				Message: fmt.Sprintf("the operator may not create OpenShell workspace %s; ask an administrator to create it", name),
			}
		}
		return mapOpenShellError(err, fmt.Sprintf("Failed to create OpenShell workspace %s", name))
	}
	return nil
}

// ensureOpenShellSandbox returns the workspace's sandbox, creating it from
// request when it does not exist. An existing sandbox is returned as it is:
// its spec is never updated. Errors are those of mapOpenShellError.
func ensureOpenShellSandbox(ctx context.Context, gateway openshellv1.ClientInterface, workspace *common.DevWorkspaceWithConfig, request *openshell.SandboxRequest) (sandbox *openshellv1.Sandbox, created bool, err error) {
	sandboxWorkspace, sandboxName := workspace.Namespace, openshell.SandboxName(workspace.Status.DevWorkspaceId)

	sandbox, err = gateway.Sandboxes().Get(ctx, sandboxWorkspace, sandboxName)
	if openshellv1.IsNotFound(err) {
		labels := map[string]string{
			openShellNamespaceLabel:         workspace.Namespace,
			constants.DevWorkspaceNameLabel: workspace.Name,
			constants.DevWorkspaceIDLabel:   workspace.Status.DevWorkspaceId,
		}
		var createOptions []openshellv1.CreateOptions
		if len(request.ServiceExposures) > 0 {
			createOptions = append(createOptions, openshellv1.CreateOptions{ServiceExposures: request.ServiceExposures})
		}
		sandbox, err = gateway.Sandboxes().Create(ctx, sandboxWorkspace, sandboxName, request.Spec, labels, createOptions...)
		switch {
		case err == nil:
			created = true
		case openshellv1.IsAlreadyExists(err):
			sandbox, err = gateway.Sandboxes().Get(ctx, sandboxWorkspace, sandboxName)
			if err != nil {
				return nil, false, mapOpenShellError(err, "Failed to get the OpenShell sandbox")
			}
		default:
			return nil, false, mapOpenShellError(err, "Failed to create the OpenShell sandbox")
		}
	} else if err != nil {
		return nil, false, mapOpenShellError(err, "Failed to get the OpenShell sandbox")
	}
	if sandbox == nil {
		return nil, false, fmt.Errorf("the OpenShell gateway returned no sandbox")
	}
	return sandbox, created, nil
}

// mapOpenShellError classifies an error from the gateway: a *dwerrors.RetryError
// for one that may go away on its own, a *dwerrors.FailError for one that will
// not, and the error itself for anything else.
func mapOpenShellError(err error, action string) error {
	switch {
	case err == nil:
		return nil
	case openshellv1.IsUnavailable(err), openshellv1.IsDeadlineExceeded(err), openshellv1.IsUnauthenticated(err), openshellv1.IsConflict(err):
		return &dwerrors.RetryError{Err: err, Message: action, RequeueAfter: openShellRetryRequeueInterval}
	case openshellv1.IsUnimplemented(err):
		return &dwerrors.FailError{
			Err:     err,
			Message: action + " (the gateway does not implement the call; the OpenShell SDK used by the operator and the gateway versions may not match)",
		}
	case openshellv1.IsInvalidArgument(err), openshellv1.IsPermissionDenied(err):
		return &dwerrors.FailError{Err: err, Message: action}
	default:
		return err
	}
}

// openShellRuntimeClassName returns the runtime class for the sandbox: the
// DevWorkspace attribute when set, else the one in the operator configuration,
// as for Deployment-based workspaces.
func openShellRuntimeClassName(template *dw.DevWorkspaceTemplateSpec, config *controllerv1alpha1.OperatorConfiguration) string {
	if template.Attributes.Exists(constants.RuntimeClassNameAttribute) {
		if runtimeClassName := template.Attributes.GetString(constants.RuntimeClassNameAttribute, nil); runtimeClassName != "" {
			return runtimeClassName
		}
	}
	if config != nil && config.Workspace != nil && config.Workspace.RuntimeClassName != nil {
		return *config.Workspace.RuntimeClassName
	}
	return ""
}

// openShellMainEndpoint returns the name of the endpoint whose URL is the
// workspace's main URL: the one with the main type, as for Deployment-based
// workspaces, else the first one. It returns "" when there are no endpoints.
func openShellMainEndpoint(template *dw.DevWorkspaceTemplateSpec) string {
	first := ""
	for _, component := range template.Components {
		if component.Container == nil {
			continue
		}
		for _, endpoint := range component.Container.Endpoints {
			if endpoint.Attributes.GetString(string(controllerv1alpha1.TypeEndpointAttribute), nil) == string(controllerv1alpha1.MainEndpointType) {
				return endpoint.Name
			}
			if first == "" {
				first = endpoint.Name
			}
		}
	}
	return first
}

// openShellMainURL asks the gateway for the URL of the main endpoint of an
// existing sandbox. A sandbox that does not expose the endpoint gives an empty
// URL and a warning. Errors are those of mapOpenShellError.
func openShellMainURL(ctx context.Context, gateway openshellv1.ClientInterface, sandboxWorkspace, sandboxName, endpointName string) (mainURL, warning string, err error) {
	if endpointName == "" {
		return "", "", nil
	}
	service, err := gateway.Services().Get(ctx, sandboxWorkspace, sandboxName, endpointName)
	if err != nil {
		if openshellv1.IsNotFound(err) {
			return "", fmt.Sprintf("Endpoint %s is not exposed by the OpenShell sandbox", endpointName), nil
		}
		return "", "", mapOpenShellError(err, fmt.Sprintf("Failed to get the URL of endpoint %s", endpointName))
	}
	if service == nil {
		return "", "", nil
	}
	return service.URL, "", nil
}

// openShellSandboxFailureMessage returns why a sandbox is in the Error phase,
// from its conditions.
func openShellSandboxFailureMessage(sandbox *openshellv1.Sandbox) string {
	message := ""
	for _, condition := range sandbox.Status.Conditions {
		if condition.Message == "" {
			continue
		}
		text := condition.Message
		if condition.Reason != "" {
			text = fmt.Sprintf("%s: %s", condition.Reason, condition.Message)
		}
		// A condition that is not true is the one that explains a failure; the last
		// one wins, and any message is better than none.
		if condition.Status != string(metav1.ConditionTrue) || message == "" {
			message = text
		}
	}
	if message == "" {
		return "the sandbox is in the Error phase"
	}
	return message
}

// finalizeOpenShell deletes the sandbox of a DevWorkspace that is being
// deleted, and removes the cleanup finalizer once the sandbox is gone. The
// OpenShell workspace is never deleted, even when this was its last sandbox.
func (r *DevWorkspaceReconciler) finalizeOpenShell(ctx context.Context, log logr.Logger, workspace *common.DevWorkspaceWithConfig, finalizeStatus *currentStatus) (reconcile.Result, error) {
	sandboxWorkspace, sandboxName, recorded := openShellSandboxNames(workspace, log)

	if workspace.Annotations[constants.OpenShellSkipCleanupAnnotation] == "true" {
		log.Info("WARNING: skipping OpenShell sandbox cleanup because the DevWorkspace has the skip annotation; the sandbox may be orphaned",
			"annotation", constants.OpenShellSkipCleanupAnnotation, "openshellWorkspace", sandboxWorkspace, "sandbox", sandboxName)
		return r.removeOpenShellFinalizer(ctx, workspace)
	}
	if !recorded {
		// The names are recorded before a sandbox is created, so there is none.
		log.Info("No OpenShell sandbox was created; clearing finalizer")
		return r.removeOpenShellFinalizer(ctx, workspace)
	}

	skipHint := fmt.Sprintf("to delete the DevWorkspace without deleting sandbox %s in OpenShell workspace %s, set annotation %s to \"true\"",
		sandboxName, sandboxWorkspace, constants.OpenShellSkipCleanupAnnotation)

	gateway, err := r.openShellClient(ctx)
	if err != nil {
		msg := fmt.Sprintf("Cannot delete the OpenShell sandbox: %s; %s", err, skipHint)
		if errors.Is(err, openshell.ErrNotConfigured) {
			msg = fmt.Sprintf("Cannot delete the OpenShell sandbox: %s; %s", openShellNotConfiguredMessage, skipHint)
		}
		log.Info(msg)
		finalizeStatus.setConditionFalse(conditions.SandboxReady, msg)
		return reconcile.Result{RequeueAfter: openShellFinalizeRetryRequeueInterval}, nil
	}

	_, err = gateway.Sandboxes().Delete(ctx, sandboxWorkspace, sandboxName, openshellv1.DeleteOptions{AllowMissing: true})
	if err == nil || openshellv1.IsNotFound(err) {
		_, err = gateway.Sandboxes().Get(ctx, sandboxWorkspace, sandboxName)
		if err == nil {
			finalizeStatus.setConditionFalse(conditions.SandboxReady, "waiting for the OpenShell sandbox to be deleted")
			return reconcile.Result{RequeueAfter: openShellProgressRequeueInterval}, nil
		}
		if openshellv1.IsNotFound(err) {
			log.Info("OpenShell sandbox deleted; clearing finalizer")
			return r.removeOpenShellFinalizer(ctx, workspace)
		}
	}

	// The gateway cannot be reached, or refuses the request. Either way the sandbox may
	// still exist, so the finalizer stays and deletion is tried again.
	gatewayAddress := ""
	if openShellConfig := wkspConfig.GetGlobalConfig().OpenShell; openShellConfig != nil {
		gatewayAddress = openShellConfig.GatewayAddress
	}
	msg := fmt.Sprintf("Failed to delete the OpenShell sandbox through gateway %s: %s; deletion will be retried, or %s", gatewayAddress, err, skipHint)
	log.Info(msg)
	finalizeStatus.setConditionFalse(conditions.SandboxReady, msg)
	return reconcile.Result{RequeueAfter: openShellFinalizeRetryRequeueInterval}, nil
}

func (r *DevWorkspaceReconciler) removeOpenShellFinalizer(ctx context.Context, workspace *common.DevWorkspaceWithConfig) (reconcile.Result, error) {
	controllerutil.RemoveFinalizer(workspace, constants.OpenShellCleanupFinalizer)
	return reconcile.Result{}, r.Update(ctx, workspace.DevWorkspace)
}
