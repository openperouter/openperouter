// SPDX-License-Identifier:Apache-2.0

package openpeerrors

import (
	"errors"
	"fmt"
	"slices"

	"github.com/openperouter/openperouter/api/v1alpha1"
)

const (
	KindUnderlay      = v1alpha1.FailedResourceKind("Underlay")
	KindL3VNI         = v1alpha1.FailedResourceKind("L3VNI")
	KindL3VPN         = v1alpha1.FailedResourceKind("L3VPN")
	KindL2VNI         = v1alpha1.FailedResourceKind("L2VNI")
	KindL2Trunk       = v1alpha1.FailedResourceKind("L2Trunk")
	KindL3Passthrough = v1alpha1.FailedResourceKind("L3Passthrough")
)

// Matches FailedResource.Message's CRD maxLength validation.
const maxFailedResourceMessageLength = 500

// ErrTransient marks a setup failure caused by the state of the host at the
// time of the call, such as OVSDB being unreachable, rather than by the
// configuration. The same configuration can succeed on a later attempt.
var ErrTransient = errors.New("transient host failure")

// ResourceError represents a per-resource error (e.g., bad VRF name, duplicate VNI).
// These are reported in status.failedResources via CollectFailures.
type ResourceError struct {
	Obj v1alpha1.FailedResource
	// Dependency names the resource whose absence caused this failure. It is
	// in-memory only: CollectFailures reports Obj, so the status schema is
	// unchanged. It lets callers react to the dependency kind without parsing
	// Obj.Message.
	Dependency *v1alpha1.FailedResource
}

// Error implements the error interface so ResourceError can be used with errors.Join.
func (v *ResourceError) Error() string {
	return fmt.Sprintf("%s/%s: %s", v.Obj.Kind, v.Obj.Name, v.Obj.Message)
}

func CollectFailures(err error) []v1alpha1.FailedResource {
	var out []v1alpha1.FailedResource
	for _, e := range unwrapAll(err) {
		if ve, ok := e.(*ResourceError); ok {
			failure := ve.Obj
			message := []rune(failure.Message)
			if len(message) > maxFailedResourceMessageLength {
				failure.Message = string(message[:maxFailedResourceMessageLength])
			}
			out = append(out, failure)
		}
	}
	return out
}

// DependencyFailures returns the resources whose failure was caused by a
// missing dependency of dependencyKind, in the order the errors were joined.
func DependencyFailures(err error, dependencyKind v1alpha1.FailedResourceKind) []v1alpha1.FailedResource {
	var out []v1alpha1.FailedResource
	for _, e := range unwrapAll(err) {
		ve, ok := e.(*ResourceError)
		if !ok || ve.Dependency == nil || ve.Dependency.Kind != dependencyKind {
			continue
		}
		out = append(out, ve.Obj)
	}
	return out
}

func IsNonResourceError(err error) bool {
	var ve *ResourceError
	return err != nil && !errors.As(err, &ve)
}

func HasUnderlayFailure(err error) bool {
	for _, e := range unwrapAll(err) {
		if ve, ok := e.(*ResourceError); ok && ve.Obj.Kind == KindUnderlay {
			return true
		}
	}
	return false
}

// unwrapAll flattens a (possibly nested) error tree into its leaf errors.
// It handles both errors.Join trees (Unwrap() []error) and single-wrapped
// errors (Unwrap() error), using an iterative stack to avoid recursion.
func unwrapAll(err error) []error {
	if err == nil {
		return nil
	}
	var out []error
	stack := []error{err}
	for len(stack) > 0 {
		n := len(stack) - 1
		e := stack[n]
		stack = stack[:n]
		if e == nil {
			continue
		}
		switch x := e.(type) {
		case interface{ Unwrap() []error }:
			subs := x.Unwrap()
			slices.Reverse(subs)
			stack = append(stack, subs...)
		case interface{ Unwrap() error }:
			stack = append(stack, x.Unwrap())
		default:
			out = append(out, e)
		}
	}
	return out
}
