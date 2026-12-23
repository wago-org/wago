// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import "fmt"

func checkDefaultable(d TypeDesc) error {
	switch d.Kind {
	case KindStruct:
		for i, f := range d.Fields {
			if f.Kind == StorageRef || f.Kind == StorageFuncRef || f.Kind == StorageExternRef {
				return fmt.Errorf("gc: struct type %d field %d is non-null ref and not defaultable", d.ID, i)
			}
		}
	case KindArray:
		if d.Elem == StorageRef || d.Elem == StorageFuncRef || d.Elem == StorageExternRef {
			return fmt.Errorf("gc: array type %d element is non-null ref and not defaultable", d.ID)
		}
	}
	return nil
}
