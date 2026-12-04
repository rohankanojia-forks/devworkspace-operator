# Run a DevWorkspace as an OpenShell sandbox through a workload-kind attribute

**Status**: Proposed
**Date**: 2026-12-04
**Deciders**: DevWorkspace Operator maintainers
**Related Issue**: [eclipse-che/che#24024](https://github.com/eclipse-che/che/issues/24024)

## Context

A DevWorkspace always runs as a Kubernetes Deployment that the operator creates in the workspace namespace. [eclipse-che/che#24024](https://github.com/eclipse-che/che/issues/24024) asks for a DevWorkspace to be able to run as an OpenShell sandbox instead. A sandbox is not a Kubernetes object the operator owns: it is created, started, stopped and deleted by calling an OpenShell Gateway over gRPC.

That raises four questions which the code alone will not explain later:

- How does a user say that a workspace should be a sandbox?
- Which component talks to the gateway?
- Who is allowed to say which gateway the operator talks to, and with which credentials?
- How does the OpenShell SDK get into the operator without affecting clusters that never use it?

The work is split across several pull requests. The first one only adds the groundwork (configuration, a client provider, the devfile mapping and the attribute constant), and nothing in the controllers or webhooks calls it yet.

## Decision

1. **A per-workspace attribute selects the workload kind.** `controller.devfile.io/workload-kind` on a DevWorkspace takes the value `deployment` (the default, and today's behaviour) or `openshell`. A workspace without the attribute is unchanged.

2. **The operator delegates sandbox creation to an OpenShell Gateway through the SDK.** The DevWorkspace controller translates the flattened devfile into an SDK `SandboxSpec` and calls the gateway with `github.com/ai-openshell/sdk-go`. The operator does not create the sandbox's underlying resources itself.

3. **The gateway is configured only in the global DevWorkspaceOperatorConfig.** The new `config.openshell` section (gateway address, OIDC client credentials, optional CA bundle) is read from the DWOC named `devworkspace-operator-config` in the operator namespace. A DWOC that a workspace references through `controller.devfile.io/devworkspace-config` can still change other settings, but its `openshell` section is ignored. The OAuth2 client secret is read from a Secret in the operator namespace.

4. **The SDK is always compiled in and inert unless configured.** `pkg/openshell` is part of every build. With no `openshell` section the operator builds no client, opens no connection and reads no Secret, and every workspace runs as a Deployment exactly as before.

## Considered Alternatives

### Alternative 1: Import the SDK behind a build tag

Compile the OpenShell code only into builds made with a dedicated Go build tag, so the default operator image carries no OpenShell code.

**Rejected because**:
- It doubles what has to be built, tested and released: every CI job and every image would exist in two variants, and the tagged one would be the less tested.
- Enabling the feature would mean replacing the operator image rather than editing the DWOC, which does not fit how the operator is delivered through OLM.
- The API types and CRD would have to exist in both variants anyway, so the tag would only hide the client code, not the feature.
- The risk the tag is meant to remove is already addressed by keeping the code inert without configuration.

### Alternative 2: Allow the gateway to be configured per namespace

Let a DWOC referenced by a workspace set its own `openshell` section, so different namespaces or teams could use different gateways.

**Rejected because**:
- The operator authenticates to the gateway with its own client credentials. Whoever can set the gateway address can make the operator send requests, and attempt to authenticate, to an endpoint of their choice.
- It would require one cached client, and one set of credentials, per configuration, with no bound on how many there are.
- No use case for several gateways has been raised. Restricting the setting now can be relaxed later; the reverse would be a breaking change.

### Alternative 3: A separate CRD and controller

Introduce a dedicated resource (for example an `OpenShellWorkspace`) with its own controller, instead of a branch in the DevWorkspace controller.

**Rejected because**:
- Tools that create workspaces, such as Che, the dashboard and the Web Terminal, work with the DevWorkspace API. A second resource would have to be supported by each of them.
- It would duplicate what the DevWorkspace controller already does and a sandbox workspace still needs: devfile flattening, configuration resolution, phases and conditions, metrics, and start and stop handling.
- A devfile would no longer be portable between the two kinds by changing one attribute.

## Consequences

### Positive

1. Existing workspaces and clusters are unaffected: the default workload kind is `deployment` and the integration is off without configuration.
2. Switching a workspace between kinds is a one-attribute change on the same resource, using the same API and tooling.
3. Only an administrator of the operator namespace can decide which gateway the operator trusts and which credentials it uses.
4. There is one build and one image to test and release.

### Negative

1. Sandboxes are external resources and carry no `ownerReferences`, so Kubernetes garbage collection does not remove them. Cleanup will depend on a finalizer on the DevWorkspace, and a failure in that path can leave a sandbox behind or block deletion.
2. The operator gains a pre-1.0, non-Kubernetes dependency. The SDK's API can change between releases, and its version has to track the version of the gateway it talks to.
3. The DevWorkspace controller gains a second code path, which every later change to workspace reconciliation has to take into account.
4. Not every devfile can run as a sandbox. The mapping accepts a single container component and rejects or drops what has no OpenShell equivalent.
5. All workspaces on a cluster share one gateway and one operator identity towards it.

### Neutral

1. The SDK and its gRPC dependencies are linked into every operator binary, whether or not the integration is used.
2. The DWOC CRD gains an optional `openshell` section.

## Open questions

These decisions have not been made yet and are deliberately left out of the Decision section above:

1. How an OpenShell workspace maps to a Kubernetes namespace.
2. Where sandbox policy and providers are configured.
3. What deleting a DevWorkspace does when the gateway is unreachable.

## References

- [eclipse-che/che#24024](https://github.com/eclipse-che/che/issues/24024) — Run a DevWorkspace as an OpenShell sandbox
- [devfile/devworkspace-operator#1752](https://github.com/devfile/devworkspace-operator/pull/1752) — Adds the OpenShell SDK as a dependency
- `pkg/openshell/` — client wrapper, cached client provider and devfile to `SandboxSpec` mapping
- `apis/controller/v1alpha1/devworkspaceoperatorconfig_types.go` — `OpenShellConfig`
- `pkg/config/sync.go` — `ResolveConfigForWorkspace` keeps the global `openshell` section
- `pkg/constants/attributes.go` — `WorkloadKindAttribute`
