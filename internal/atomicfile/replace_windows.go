// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build windows

package atomicfile

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/wago-org/wago/internal/windowsfilepath"
	"golang.org/x/sys/windows"
)

const (
	windowsErrorSharingViolation = syscall.Errno(32)
	windowsErrorLockViolation    = syscall.Errno(33)
	windowsReplaceRetryDelay     = 10 * time.Millisecond
	windowsReplaceRetryTimeout   = 2 * time.Second
)

type fileRenameInfo struct {
	flags          uint32
	rootDirectory  windows.Handle
	fileNameLength uint32
	fileName       [1]uint16
}

func replaceExisting(source, destination string) error {
	sourcePointer, err := windowsfilepath.UTF16PtrFromString(source)
	if err != nil {
		return err
	}
	buffer, info, err := windowsRenameInformation(destination)
	if err != nil {
		return err
	}
	class := uint32(windows.FileRenameInfoEx)
	deadline := time.Now().Add(windowsReplaceRetryTimeout)
	clearedReadOnly := false
	for {
		handle, err := windows.CreateFile(sourcePointer, windows.DELETE,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
			windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
		if err == nil {
			err = setWindowsRenameInformation(handle, class, info, buffer)
			if closeErr := windows.CloseHandle(handle); closeErr != nil {
				return errors.Join(err, closeErr)
			}
			if class == windows.FileRenameInfoEx && unsupportedWindowsRenameInfo(err) {
				class = windows.FileRenameInfo
				info.flags = windows.FILE_RENAME_REPLACE_IF_EXISTS
				continue
			}
		}
		if errors.Is(err, syscall.ERROR_ACCESS_DENIED) && !clearedReadOnly {
			clearedReadOnly = true
			if clearWindowsReadOnly(destination) == nil {
				continue
			}
		}
		if err == nil || !retryableWindowsReplaceError(err) || !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(windowsReplaceRetryDelay)
	}
}

func replaceExistingHandle(handle windows.Handle, destination string) error {
	buffer, info, err := windowsRenameInformation(destination)
	if err != nil {
		return err
	}
	class := uint32(windows.FileRenameInfoEx)
	deadline := time.Now().Add(windowsReplaceRetryTimeout)
	clearedReadOnly := false
	for {
		err := setWindowsRenameInformation(handle, class, info, buffer)
		if class == windows.FileRenameInfoEx && unsupportedWindowsRenameInfo(err) {
			class = windows.FileRenameInfo
			info.flags = windows.FILE_RENAME_REPLACE_IF_EXISTS
			continue
		}
		if errors.Is(err, syscall.ERROR_ACCESS_DENIED) && !clearedReadOnly {
			clearedReadOnly = true
			if clearWindowsReadOnly(destination) == nil {
				continue
			}
		}
		if err == nil || !retryableWindowsReplaceError(err) || !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(windowsReplaceRetryDelay)
	}
}

func clearWindowsReadOnly(path string) error {
	pointer, err := windowsfilepath.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	attrs, err := windows.GetFileAttributes(pointer)
	if err != nil {
		return err
	}
	if attrs&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return syscall.ERROR_ACCESS_DENIED
	}
	if attrs&windows.FILE_ATTRIBUTE_READONLY == 0 {
		return syscall.ERROR_ACCESS_DENIED
	}
	updated := attrs &^ windows.FILE_ATTRIBUTE_READONLY
	if updated == 0 {
		updated = windows.FILE_ATTRIBUTE_NORMAL
	}
	return windows.SetFileAttributes(pointer, updated)
}

func removeTempFile(path string) error {
	err := os.Remove(path)
	if err == nil || os.IsNotExist(err) {
		return nil
	}
	if clearWindowsReadOnly(path) == nil {
		if retryErr := os.Remove(path); retryErr == nil || os.IsNotExist(retryErr) {
			return nil
		}
	}
	return err
}

func windowsRenameInformation(destination string) ([]uint16, *fileRenameInfo, error) {
	destination, err := filepath.Abs(destination)
	if err != nil {
		return nil, nil, err
	}
	destination = windowsfilepath.Normalize(destination)
	const nameOffset = int(unsafe.Offsetof(fileRenameInfo{}.fileName)) / 2
	buffer := make([]uint16, nameOffset, nameOffset+len(destination)+1)
	for _, character := range destination {
		if character == 0 {
			return nil, nil, syscall.EINVAL
		}
		buffer = utf16.AppendRune(buffer, character)
	}
	buffer = append(buffer, 0)
	info := (*fileRenameInfo)(unsafe.Pointer(&buffer[0]))
	info.flags = windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS
	info.fileNameLength = uint32((len(buffer) - nameOffset - 1) * 2)
	return buffer, info, nil
}

func setWindowsRenameInformation(handle windows.Handle, class uint32, info *fileRenameInfo, buffer []uint16) error {
	return windows.SetFileInformationByHandle(handle, class,
		(*byte)(unsafe.Pointer(info)), uint32(len(buffer)*2))
}

func unsupportedWindowsRenameInfo(err error) bool {
	// Older file systems support replacement without POSIX handle semantics.
	return errors.Is(err, windows.ERROR_INVALID_PARAMETER) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_INVALID_FUNCTION)
}

func retryableWindowsReplaceError(err error) bool {
	return errors.Is(err, syscall.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windowsErrorSharingViolation) ||
		errors.Is(err, windowsErrorLockViolation)
}
