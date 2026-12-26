//go:build windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package portableruntime

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The private boundary: the current user, LocalSystem and Administrators get
// full access to the object and, on directories, to everything later created
// below it. Nobody else is granted anything.
//
// Every write goes through SetKernelObjectSecurity on one open handle, which
// changes exactly that object. SetNamedSecurityInfo and SetSecurityInfo
// re-propagate inheritable entries into every existing descendant on each
// call, even when the DACL is unchanged: measured on this machine, one call on
// the root of a 51 001-entry tree took 4.4 s, against 0 ms for the kernel call.
// Children created later inherit the root's entries either way.

// privateFileAllAccess is FILE_ALL_ACCESS.
const privateFileAllAccess = windows.ACCESS_MASK(0x1F01FF)

// privateDACLControl stores the DACL as protected and auto-inherited, which is
// the form SetNamedSecurityInfo writes, so children created later carry the
// usual auto-inherited flags.
const privateDACLControl = windows.SE_DACL_PROTECTED | windows.SE_DACL_AUTO_INHERIT_REQ | windows.SE_DACL_AUTO_INHERITED

type privatePrincipals struct {
	user, system, administrators *windows.SID
}

func currentPrivatePrincipals() (privatePrincipals, error) {
	tokenUser, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return privatePrincipals{}, fmt.Errorf("read current user SID: %w", err)
	}
	user, err := tokenUser.User.Sid.Copy()
	if err != nil {
		return privatePrincipals{}, fmt.Errorf("copy current user SID: %w", err)
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return privatePrincipals{}, fmt.Errorf("create LocalSystem SID: %w", err)
	}
	administrators, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return privatePrincipals{}, fmt.Errorf("create Administrators SID: %w", err)
	}
	return privatePrincipals{user: user, system: system, administrators: administrators}, nil
}

func (p privatePrincipals) required() []*windows.SID {
	return []*windows.SID{p.user, p.system, p.administrators}
}

func (p privatePrincipals) isRequired(sid *windows.SID) bool {
	return sid.Equals(p.user) || sid.Equals(p.system) || sid.Equals(p.administrators)
}

// isSandboxSID reports AppContainer and capability SIDs (S-1-15-2-*,
// S-1-15-3-*). WebView2 grants them to its own sandboxed processes. They
// never widen access to another user: a sandboxed process must pass the
// ordinary user check as well.
func isSandboxSID(sid *windows.SID) bool {
	return strings.HasPrefix(sid.String(), "S-1-15-")
}

// isOwnerPlaceholderSID reports CREATOR OWNER (S-1-3-0), which becomes the
// creating user on inheritance, and OWNER RIGHTS (S-1-3-4), which only limits
// what the owner may do.
func isOwnerPlaceholderSID(sid *windows.SID) bool {
	value := sid.String()
	return value == "S-1-3-0" || value == "S-1-3-4"
}

type privateACE struct {
	kind  byte
	flags byte
	mask  windows.ACCESS_MASK
	sid   *windows.SID
}

func daclEntries(descriptor *windows.SECURITY_DESCRIPTOR) ([]privateACE, bool, error) {
	if descriptor == nil {
		return nil, false, nil
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		return nil, false, err
	}
	if dacl == nil {
		// A NULL DACL grants everyone every right.
		return nil, false, nil
	}
	entries := make([]privateACE, 0, dacl.AceCount)
	for index := uint32(0); index < uint32(dacl.AceCount); index++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, index, &ace); err != nil {
			return nil, false, err
		}
		entry := privateACE{kind: ace.Header.AceType, flags: ace.Header.AceFlags, mask: ace.Mask}
		if entry.kind == windows.ACCESS_ALLOWED_ACE_TYPE || entry.kind == windows.ACCESS_DENIED_ACE_TYPE {
			entry.sid = (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		}
		entries = append(entries, entry)
	}
	return entries, true, nil
}

// rootIsPrivate reports whether a private root already carries the boundary:
// a protected DACL that grants the three principals full access to the root
// and, through inheritance, to its future children, and that grants nobody
// else anything except sandbox SIDs. It accepts the split form older releases
// wrote through SetNamedSecurityInfo (FA plus an inherit-only GA entry) and the
// single OICI entry this release writes.
func (p privatePrincipals) rootIsPrivate(descriptor *windows.SECURITY_DESCRIPTOR) bool {
	control, _, err := descriptor.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		return false
	}
	entries, present, err := daclEntries(descriptor)
	if err != nil || !present {
		return false
	}
	effective := make([]bool, 3)
	inherited := make([]bool, 3)
	for _, entry := range entries {
		if entry.kind != windows.ACCESS_ALLOWED_ACE_TYPE || entry.sid == nil {
			return false
		}
		if isSandboxSID(entry.sid) {
			continue
		}
		matched := false
		for index, sid := range p.required() {
			if entry.sid.Equals(sid) {
				matched = true
				if entry.flags&windows.INHERITED_ACE != 0 {
					return false
				}
				full := entry.mask&privateFileAllAccess == privateFileAllAccess || entry.mask&windows.GENERIC_ALL != 0
				if !full {
					return false
				}
				if entry.flags&windows.INHERIT_ONLY_ACE == 0 {
					effective[index] = true
				}
				both := uint8(windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE)
				if entry.flags&both == both && entry.flags&windows.NO_PROPAGATE_INHERIT_ACE == 0 {
					inherited[index] = true
				}
			}
		}
		if !matched {
			return false
		}
	}
	for slot := range effective {
		if !effective[slot] || !inherited[slot] {
			return false
		}
	}
	return true
}

// entryIsPrivate reports whether an existing object below a private root
// grants access only to the boundary's principals. Deny entries only take
// access away and are accepted; any other entry type is treated as unknown.
func (p privatePrincipals) entryIsPrivate(descriptor *windows.SECURITY_DESCRIPTOR) bool {
	entries, present, err := daclEntries(descriptor)
	if err != nil || !present {
		return false
	}
	for _, entry := range entries {
		switch entry.kind {
		case windows.ACCESS_DENIED_ACE_TYPE:
		case windows.ACCESS_ALLOWED_ACE_TYPE:
			if !p.isRequired(entry.sid) && !isSandboxSID(entry.sid) && !isOwnerPlaceholderSID(entry.sid) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// privateACL builds the boundary for one object. Sandbox grants found on
// previous are kept so that a repaired WebView2 file stays reachable for the
// browser's own sandboxed processes. Roots pass no previous descriptor: a
// root's old entries may come from the folder outside the boundary, and
// older-style descriptors do not mark which entries were inherited.
func (p privatePrincipals) privateACL(directory bool, previous *windows.SECURITY_DESCRIPTOR) (*windows.ACL, error) {
	inheritance := uint32(windows.NO_INHERITANCE)
	if directory {
		inheritance = windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT
	}
	explicit := make([]windows.EXPLICIT_ACCESS, 0, 4)
	for index, sid := range p.required() {
		trusteeType := windows.TRUSTEE_TYPE(windows.TRUSTEE_IS_WELL_KNOWN_GROUP)
		if index == 0 {
			trusteeType = windows.TRUSTEE_IS_USER
		}
		explicit = append(explicit, windows.EXPLICIT_ACCESS{
			AccessPermissions: privateFileAllAccess,
			AccessMode:        windows.SET_ACCESS,
			Inheritance:       inheritance,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  trusteeType,
				TrusteeValue: windows.TrusteeValueFromSID(sid),
			},
		})
	}
	entries, _, err := daclEntries(previous)
	if err != nil {
		entries = nil
	}
	for _, entry := range entries {
		if entry.kind != windows.ACCESS_ALLOWED_ACE_TYPE || entry.sid == nil || !isSandboxSID(entry.sid) {
			continue
		}
		kept := uint32(windows.NO_INHERITANCE)
		if directory {
			kept = uint32(entry.flags) & (windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE |
				windows.NO_PROPAGATE_INHERIT_ACE | windows.INHERIT_ONLY_ACE)
		}
		explicit = append(explicit, windows.EXPLICIT_ACCESS{
			AccessPermissions: entry.mask,
			AccessMode:        windows.GRANT_ACCESS,
			Inheritance:       kept,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(entry.sid),
			},
		})
	}
	return windows.ACLFromEntries(explicit, nil)
}

func openPrivateObject(path string, access uint32) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	// READ_CONTROL and WRITE_DAC are not subject to share modes, so a file
	// another process holds open is still inspected. The reparse flag makes
	// a link the object itself instead of its target.
	return windows.CreateFile(name, access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
}

func handleAttributes(handle windows.Handle) (uint32, error) {
	var information windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &information); err != nil {
		return 0, err
	}
	return information.FileAttributes, nil
}

// writePrivateDACL replaces the DACL of exactly one object. It reopens the
// object for WRITE_DAC and decides file or directory from the open handle, so
// an entry swapped for a link after it was listed is left alone.
func writePrivateDACL(path string, p privatePrincipals, previous *windows.SECURITY_DESCRIPTOR) error {
	handle, err := openPrivateObject(path, windows.READ_CONTROL|windows.WRITE_DAC)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	attributes, err := handleAttributes(handle)
	if err != nil {
		return fmt.Errorf("inspect %q: %w", path, err)
	}
	if attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errPrivateEntryIsLink
	}
	acl, err := p.privateACL(attributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0, previous)
	if err != nil {
		return fmt.Errorf("build ACL for %q: %w", path, err)
	}
	descriptor, err := windows.NewSecurityDescriptor()
	if err != nil {
		return err
	}
	if err := descriptor.SetDACL(acl, true, false); err != nil {
		return err
	}
	if err := descriptor.SetControl(privateDACLControl, privateDACLControl); err != nil {
		return err
	}
	if err := windows.SetKernelObjectSecurity(handle, windows.DACL_SECURITY_INFORMATION, descriptor); err != nil {
		return fmt.Errorf("protect ACL for %q: %w", path, err)
	}
	return nil
}

var procGetKernelObjectSecurity = windows.NewLazySystemDLL("advapi32.dll").NewProc("GetKernelObjectSecurity")

// storedSecurityDescriptor returns the descriptor exactly as the file system
// stores it. GetSecurityInfo and GetNamedSecurityInfo also read the parent of
// an object whose DACL predates auto-inheritance and recompute its inherited
// flags from it; this read touches only the one object.
func storedSecurityDescriptor(handle windows.Handle, information windows.SECURITY_INFORMATION) (*windows.SECURITY_DESCRIPTOR, error) {
	const word = uint32(unsafe.Sizeof(uintptr(0)))
	size := uint32(512)
	for attempt := 0; attempt < 4; attempt++ {
		// A SECURITY_DESCRIPTOR is read through pointer-sized fields, so the
		// buffer is allocated pointer-aligned, as x/sys does for its copies.
		buffer := make([]uintptr, (size+word-1)/word)
		var needed uint32
		ok, _, callErr := procGetKernelObjectSecurity.Call(
			uintptr(handle),
			uintptr(information),
			uintptr(unsafe.Pointer(&buffer[0])),
			uintptr(size),
			uintptr(unsafe.Pointer(&needed)),
		)
		if ok != 0 {
			return (*windows.SECURITY_DESCRIPTOR)(unsafe.Pointer(&buffer[0])), nil
		}
		if !errors.Is(callErr, windows.ERROR_INSUFFICIENT_BUFFER) || needed <= size {
			return nil, callErr
		}
		size = needed
	}
	return nil, windows.ERROR_INSUFFICIENT_BUFFER
}

func readPrivateDescriptor(path string) (*windows.SECURITY_DESCRIPTOR, uint32, error) {
	handle, err := openPrivateObject(path, windows.READ_CONTROL)
	if err != nil {
		return nil, 0, err
	}
	defer windows.CloseHandle(handle)
	attributes, err := handleAttributes(handle)
	if err != nil {
		return nil, 0, err
	}
	descriptor, err := storedSecurityDescriptor(handle, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return nil, 0, err
	}
	return descriptor, attributes, nil
}

// hardenSecurityDirectory writes the boundary on every entry of root, root
// included, and refuses reparse points. It is the explicit repair used where
// the tree is known to be small; startup never calls it.
func hardenSecurityDirectory(root string) error {
	principals, err := currentPrivatePrincipals()
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect %q: %w", path, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 || isPortableReparsePoint(info) {
			return fmt.Errorf("refuse reparse point in portable private directory: %q", path)
		}
		if err := writePrivateDACL(path, principals, nil); err != nil {
			if errors.Is(err, errPrivateEntryIsLink) {
				return fmt.Errorf("refuse reparse point in portable private directory: %q", path)
			}
			return err
		}
		return nil
	})
}

// protectPrivateDirectoryRoot makes one existing directory a private root. It
// reads the DACL first and writes only when the boundary is missing, so a
// launch normally performs no ACL write at all. It reports whether it wrote.
func protectPrivateDirectoryRoot(root string) (bool, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return false, err
	}
	if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 || isPortableReparsePoint(info) {
		return false, fmt.Errorf("refuse non-directory or reparse-point private root: %q", root)
	}
	principals, err := currentPrivatePrincipals()
	if err != nil {
		return false, err
	}
	descriptor, attributes, err := readPrivateDescriptor(root)
	if err != nil {
		return false, fmt.Errorf("read ACL for %q: %w", root, err)
	}
	if attributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false, fmt.Errorf("refuse non-directory or reparse-point private root: %q", root)
	}
	if principals.rootIsPrivate(descriptor) {
		return false, nil
	}
	if err := writePrivateDACL(root, principals, nil); err != nil {
		if errors.Is(err, errPrivateEntryIsLink) {
			return false, fmt.Errorf("refuse non-directory or reparse-point private root: %q", root)
		}
		return false, err
	}
	return true, nil
}

// newPrivateEntryRepairer returns the per-entry step of the repair walk: read
// the DACL and rewrite it only when it grants someone outside the boundary.
// The identity names the user the boundary is written for; a stamp written for
// another user does not count.
func newPrivateEntryRepairer() (string, privateEntryFunc, error) {
	principals, err := currentPrivatePrincipals()
	if err != nil {
		return "", nil, err
	}
	return principals.user.String(), func(path string) (bool, error) {
		descriptor, attributes, err := readPrivateDescriptor(path)
		if err != nil {
			return false, err
		}
		if attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return false, errPrivateEntryIsLink
		}
		if principals.entryIsPrivate(descriptor) {
			return false, nil
		}
		if err := writePrivateDACL(path, principals, descriptor); err != nil {
			return false, err
		}
		return true, nil
	}, nil
}

func isPortableReparsePoint(info fs.FileInfo) bool {
	data, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

func portableCreationTime(info fs.FileInfo) (time.Time, bool) {
	data, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if !ok {
		return time.Time{}, false
	}
	return time.Unix(0, data.CreationTime.Nanoseconds()), true
}
