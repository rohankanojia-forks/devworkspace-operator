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

package handler

import (
	"errors"
	"fmt"

	dwv2 "github.com/devfile/api/v2/pkg/apis/workspaces/v1alpha2"
	"k8s.io/apimachinery/pkg/api/equality"

	"github.com/devfile/devworkspace-operator/pkg/constants"
	"github.com/devfile/devworkspace-operator/pkg/openshell"
)

// validateWorkloadKindOnCreate rejects a new DevWorkspace whose workload-kind
// attribute cannot be honoured, as far as that can be judged from the
// DevWorkspace alone. The gateway configuration and the experimental flag are
// checked by the controller, not here.
func validateWorkloadKindOnCreate(wksp *dwv2.DevWorkspace) error {
	kind, err := workloadKind(wksp)
	if err != nil {
		return err
	}
	return validateWorkloadShape(wksp, kind)
}

// validateWorkloadKindOnUpdate rejects a change of the workload kind once the
// DevWorkspace has an ID, and applies the checks made on creation to a changed
// template.
//
// A template that did not change is not checked again, so that updates that
// leave it alone always pass: stopping the workspace, and the controller adding
// or removing its finalizers and annotations.
func validateWorkloadKindOnUpdate(oldWksp, newWksp *dwv2.DevWorkspace) error {
	newKind, newErr := workloadKind(newWksp)

	if oldWksp.Status.DevWorkspaceId != "" {
		// An invalid value on either side is reported by the checks below
		// instead, and only when the template changed.
		oldKind, oldErr := workloadKind(oldWksp)
		if newErr == nil && oldErr == nil && oldKind != newKind {
			return fmt.Errorf("attribute %s cannot be changed once the DevWorkspace has been created: it is %q and cannot become %q",
				constants.WorkloadKindAttribute, oldKind, newKind)
		}
	}

	if equality.Semantic.DeepEqual(oldWksp.Spec.Template, newWksp.Spec.Template) &&
		equality.Semantic.DeepEqual(oldWksp.Spec.Contributions, newWksp.Spec.Contributions) {
		return nil
	}
	if newErr != nil {
		return newErr
	}
	return validateWorkloadShape(newWksp, newKind)
}

// workloadKind returns the workload kind a DevWorkspace asks for. A missing
// attribute means constants.WorkloadKindDeployment. Any other value than the
// two supported ones is an error.
func workloadKind(wksp *dwv2.DevWorkspace) (string, error) {
	attributes := wksp.Spec.Template.Attributes
	if !attributes.Exists(constants.WorkloadKindAttribute) {
		return constants.WorkloadKindDeployment, nil
	}
	var attrErr error
	kind := attributes.GetString(constants.WorkloadKindAttribute, &attrErr)
	if attrErr != nil {
		return "", fmt.Errorf("attribute %s must be a string: allowed values are %q and %q",
			constants.WorkloadKindAttribute, constants.WorkloadKindDeployment, constants.WorkloadKindOpenShell)
	}
	switch kind {
	case constants.WorkloadKindDeployment, constants.WorkloadKindOpenShell:
		return kind, nil
	default:
		return "", fmt.Errorf("invalid value %q for attribute %s: allowed values are %q and %q",
			kind, constants.WorkloadKindAttribute, constants.WorkloadKindDeployment, constants.WorkloadKindOpenShell)
	}
}

// validateWorkloadShape rejects an openshell DevWorkspace whose devfile cannot
// run as a sandbox. A template with a parent or contributions is not checked,
// because its final shape is only known once it is flattened; the controller
// repeats the check then.
func validateWorkloadShape(wksp *dwv2.DevWorkspace, kind string) error {
	if kind != constants.WorkloadKindOpenShell {
		return nil
	}
	if wksp.Spec.Template.Parent != nil || len(wksp.Spec.Contributions) > 0 {
		return nil
	}
	if _, err := openshell.ToSandboxRequest(&wksp.Spec.Template, ""); errors.Is(err, openshell.ErrUnsupportedDevfile) {
		return err
	}
	return nil
}
