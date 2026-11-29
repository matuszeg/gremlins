//go:build windows

/*
 * Copyright 2022 The Gremlins Authors
 *
 *    Licensed under the Apache License, Version 2.0 (the "License");
 *    you may not use this file except in compliance with the License.
 *    You may obtain a copy of the License at
 *
 *        http://www.apache.org/licenses/LICENSE-2.0
 *
 *    Unless required by applicable law or agreed to in writing, software
 *    distributed under the License is distributed on an "AS IS" BASIS,
 *    WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *    See the License for the specific language governing permissions and
 *    limitations under the License.
 */

package procgroup

import (
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// killRounds bounds how many times Kill looks again for descendants. A process
// in the tree can start another between one look and the kill that follows it,
// so one pass is not enough; the bound keeps a tree that keeps spawning from
// holding Kill forever.
const killRounds = 5

// exitWait is how long Kill waits for each process it terminated to be gone,
// in milliseconds. TerminateProcess only starts the termination, and a process
// still exiting keeps its files locked and its pipes open.
const exitWait = 2000

// Setup configures the command to run in a new process group, so that a
// console interrupt meant for gremlins does not reach it.
func Setup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags = syscall.CREATE_NEW_PROCESS_GROUP
}

// Kill kills the process and every process it started, directly or not.
//
// Windows has no process group a signal could be sent to, and killing `go`
// alone leaves the test binary it started running: it goes on using the CPU
// and holding the work directory's files open, which on Windows means they
// cannot be removed. So the tree is found from each process's parent ID and
// every process in it is terminated.
//
// The command's own handle keeps its process ID from being reused while Kill
// runs, and a process is only taken for a child when it was created after
// its parent, so a process whose ID merely matches the parent ID of a process
// that outlived its own parent is never killed.
func Kill(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	root := uint32(cmd.Process.Pid) //nolint:gosec // G115: a process ID is a DWORD on Windows
	err := cmd.Process.Kill()
	for range killRounds {
		tree := descendants(root)
		if len(tree) == 0 {
			break
		}
		for _, h := range tree {
			_ = windows.TerminateProcess(h, 1)
			_, _ = windows.WaitForSingleObject(h, exitWait)
			_ = windows.CloseHandle(h)
		}
	}

	return err
}

// descendants returns a handle to every live process below root, which the
// caller closes.
func descendants(root uint32) []windows.Handle {
	rootCreated, ok := created(root)
	if !ok {
		return nil
	}
	children := childrenByParent()
	var tree []windows.Handle
	type node struct {
		pid     uint32
		created int64
	}
	queue := []node{{pid: root, created: rootCreated}}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		for _, pid := range children[parent.pid] {
			h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, pid)
			if err != nil {
				continue
			}
			at, ok := creationTime(h)
			if !ok || at < parent.created {
				_ = windows.CloseHandle(h)

				continue
			}
			tree = append(tree, h)
			queue = append(queue, node{pid: pid, created: at})
		}
	}

	return tree
}

// childrenByParent maps each process ID to the IDs of the processes that name
// it as their parent, from one snapshot of the processes running now.
func childrenByParent() map[uint32][]uint32 {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer func() { _ = windows.CloseHandle(snapshot) }()
	children := map[uint32][]uint32{}
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if entry.ProcessID != entry.ParentProcessID {
			children[entry.ParentProcessID] = append(children[entry.ParentProcessID], entry.ProcessID)
		}
	}

	return children
}

// created is the creation time of the process with this ID.
func created(pid uint32) (int64, bool) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, false
	}
	defer func() { _ = windows.CloseHandle(h) }()

	return creationTime(h)
}

// creationTime is the creation time of the process h refers to, in the
// FILETIME's 100-nanosecond intervals.
func creationTime(h windows.Handle) (int64, bool) {
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return 0, false
	}

	return creation.Nanoseconds(), true
}
