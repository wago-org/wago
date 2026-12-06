// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors


package wasm

import (
	"github.com/wago-org/wago/internal/buildfeatures"
)

func (v *moduleValidator) validateTypeGraph() error {
	plainFunctionTypes := true
	for gi, rt := range v.m.Types {
		plainFunctionTypes = plainFunctionTypes && len(rt.SubTypes) == 1
		for si, st := range rt.SubTypes {
			plainFunctionTypes = plainFunctionTypes && st.Comp.Kind == CompFunc && len(st.Supers) == 0 &&
				!st.Metadata.Describes.Present() && !st.Metadata.Descriptor.Present()
			if buildfeatures.GC != 0 {
				if err := v.validateDeclaredSubtype(&st, gi, si); err != nil {
					return err
				}
			} else if st.HasPrefix || len(st.Supers) != 0 || st.Metadata.Describes.Present() || st.Metadata.Descriptor.Present() {
				return v.err(ErrUnsupportedFeature, "gc is disabled in this build")
			}
			if err := v.validateCompTypeInRecGroup(st.Comp, gi); err != nil {
				return err
			}
		}
	}
	v.plainFunctionTypes = plainFunctionTypes && !v.hasDeclarationRefs
	if buildfeatures.GC != 0 && !v.plainFunctionTypes {
		if err := v.validateSubtypeMetadata(); err != nil {
			return err
		}
	}
	return nil
}
