// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"errors"

	wruntime "github.com/wago-org/wago/src/core/runtime"
)

func (in *Instance) decorateTrap(err error) error {
	if err == nil || in == nil || in.c == nil {
		return err
	}
	var trap *wruntime.TrapError
	if !errors.As(err, &trap) {
		return err
	}
	owner, pending := railshotTrapOwner(in, trap)
	if !pending || owner == nil || owner.c == nil {
		return err
	}
	for index := range trap.Frames {
		if trap.Frames[index].FunctionName == "" {
			trap.Frames[index].FunctionName = owner.c.functionDisplayName(trap.Frames[index].FunctionIndex)
		}
		if nameSectionForImage && trap.Frames[index].File == "" && trap.Frames[index].HasProgramCounter {
			if file, line, col, ok := owner.c.lookupTrapSourceLocation(trap.Frames[index].FunctionIndex, trap.Frames[index].ProgramCounter); ok {
				trap.Frames[index].File = file
				trap.Frames[index].Line = line
				trap.Frames[index].Column = col
			}
		}
	}
	return err
}

func (c *Compiled) functionDisplayName(index uint32) string {
	if nameSectionForImage && c.Names != nil {
		for _, association := range c.Names.FunctionNames {
			if association.Index == index {
				return association.Name
			}
		}
	}
	var displayName string
	found := false
	for name, function := range c.Exports {
		if function >= 0 && uint32(function) == index && (!found || name < displayName) {
			displayName = name
			found = true
		}
	}
	return displayName
}
