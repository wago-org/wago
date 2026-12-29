// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

// stagedGCTypeSubtypingProduct identifies exact collector-free products from
// gc/type-subtyping.wast.
type stagedGCTypeSubtypingProduct uint8

const (
	stagedGCTypeSubtypingDeclarations stagedGCTypeSubtypingProduct = iota + 1
	stagedGCTypeSubtypingRecursiveFunctions
	stagedGCTypeSubtypingRefFuncGlobals
	stagedGCTypeSubtypingRefTestSingle
	stagedGCTypeSubtypingRefTestMulti
	stagedGCTypeSubtypingRefTestDirectionFalse
	stagedGCTypeSubtypingRuntimeCallCast
	stagedGCTypeSubtypingRuntimeFinalityCallCast
	stagedGCTypeSubtypingRuntimeTypedTableCall
	stagedGCTypeSubtypingLinkProvider
	stagedGCTypeSubtypingLinkConsumer
	stagedGCTypeSubtypingFinalityLinkProvider
	stagedGCTypeSubtypingFinalityLinkConsumer
	stagedGCTypeSubtypingStructLinkProvider
	stagedGCTypeSubtypingStructLinkConsumer
	stagedGCTypeSubtypingStructProjectionLinkProvider
	stagedGCTypeSubtypingStructProjectionLinkConsumer
	stagedGCTypeSubtypingStructMismatchLinkProvider
	stagedGCTypeSubtypingStructMismatchLinkConsumer
	stagedGCTypeSubtypingIndependentStructLinkProvider
	stagedGCTypeSubtypingIndependentStructLinkConsumer
	stagedGCTypeSubtypingExtendedProjectionLinkProvider
	stagedGCTypeSubtypingExtendedProjectionLinkConsumer
	stagedGCTypeSubtypingDuplicateRecursiveLinkProvider
	stagedGCTypeSubtypingDuplicateRecursiveLinkConsumer
	stagedGCTypeSubtypingExtendedRecursiveLinkProvider
	stagedGCTypeSubtypingExtendedRecursiveLinkConsumer
	stagedGCTypeSubtypingCrossGroupMismatchLinkProvider
	stagedGCTypeSubtypingCrossGroupMismatchLinkConsumer
	stagedGCTypeSubtypingTransitiveMismatchLinkProvider
	stagedGCTypeSubtypingTransitiveMismatchLinkConsumer
	stagedGCTypeSubtypingNonFlatExport
)

func (p stagedGCTypeSubtypingProduct) usesRefTest() bool {
	return p == stagedGCTypeSubtypingRefTestSingle || p == stagedGCTypeSubtypingRefTestMulti || p == stagedGCTypeSubtypingRefTestDirectionFalse
}

func (p stagedGCTypeSubtypingProduct) usesRuntimeFunctionIdentity() bool {
	return p == stagedGCTypeSubtypingRuntimeCallCast || p == stagedGCTypeSubtypingRuntimeFinalityCallCast || p == stagedGCTypeSubtypingRuntimeTypedTableCall || p == stagedGCTypeSubtypingNonFlatExport
}

func (p stagedGCTypeSubtypingProduct) usesLinkFunctionIdentity() bool {
	return p == stagedGCTypeSubtypingLinkProvider || p == stagedGCTypeSubtypingLinkConsumer || p == stagedGCTypeSubtypingFinalityLinkProvider || p == stagedGCTypeSubtypingFinalityLinkConsumer || p == stagedGCTypeSubtypingStructLinkProvider || p == stagedGCTypeSubtypingStructLinkConsumer || p == stagedGCTypeSubtypingStructProjectionLinkProvider || p == stagedGCTypeSubtypingStructProjectionLinkConsumer || p == stagedGCTypeSubtypingStructMismatchLinkProvider || p == stagedGCTypeSubtypingStructMismatchLinkConsumer || p == stagedGCTypeSubtypingIndependentStructLinkProvider || p == stagedGCTypeSubtypingIndependentStructLinkConsumer || p == stagedGCTypeSubtypingExtendedProjectionLinkProvider || p == stagedGCTypeSubtypingExtendedProjectionLinkConsumer || p == stagedGCTypeSubtypingDuplicateRecursiveLinkProvider || p == stagedGCTypeSubtypingDuplicateRecursiveLinkConsumer || p == stagedGCTypeSubtypingExtendedRecursiveLinkProvider || p == stagedGCTypeSubtypingExtendedRecursiveLinkConsumer || p == stagedGCTypeSubtypingCrossGroupMismatchLinkProvider || p == stagedGCTypeSubtypingCrossGroupMismatchLinkConsumer || p == stagedGCTypeSubtypingTransitiveMismatchLinkProvider || p == stagedGCTypeSubtypingTransitiveMismatchLinkConsumer
}

func (p stagedGCTypeSubtypingProduct) linkProviderProduct() stagedGCTypeSubtypingProduct {
	switch p {
	case stagedGCTypeSubtypingLinkConsumer:
		return stagedGCTypeSubtypingLinkProvider
	case stagedGCTypeSubtypingFinalityLinkConsumer:
		return stagedGCTypeSubtypingFinalityLinkProvider
	case stagedGCTypeSubtypingStructLinkConsumer:
		return stagedGCTypeSubtypingStructLinkProvider
	case stagedGCTypeSubtypingStructProjectionLinkConsumer:
		return stagedGCTypeSubtypingStructProjectionLinkProvider
	case stagedGCTypeSubtypingStructMismatchLinkConsumer:
		return stagedGCTypeSubtypingStructMismatchLinkProvider
	case stagedGCTypeSubtypingIndependentStructLinkConsumer:
		return stagedGCTypeSubtypingIndependentStructLinkProvider
	case stagedGCTypeSubtypingExtendedProjectionLinkConsumer:
		return stagedGCTypeSubtypingExtendedProjectionLinkProvider
	case stagedGCTypeSubtypingDuplicateRecursiveLinkConsumer:
		return stagedGCTypeSubtypingDuplicateRecursiveLinkProvider
	case stagedGCTypeSubtypingExtendedRecursiveLinkConsumer:
		return stagedGCTypeSubtypingExtendedRecursiveLinkProvider
	case stagedGCTypeSubtypingCrossGroupMismatchLinkConsumer:
		return stagedGCTypeSubtypingCrossGroupMismatchLinkProvider
	case stagedGCTypeSubtypingTransitiveMismatchLinkConsumer:
		return stagedGCTypeSubtypingTransitiveMismatchLinkProvider
	default:
		return 0
	}
}

func (p stagedGCTypeSubtypingProduct) isLinkConsumer() bool {
	return p.linkProviderProduct() != 0
}
