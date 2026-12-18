// SPDX-License-Identifier: MPL-2.0

// Command packhelper appends a separately built confinement helper to a
// runtime executable. The runtime verifies its build-stamped SHA-256 before
// materializing the platform's launch image.
package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/wippyai/runtime/internal/atomicfile"
	"github.com/wippyai/runtime/service/exec/native/helperimage"
)

func pack(runtimePath, helperPath, expectedSHA256 string) error {
	runtimeFile, err := os.Open(runtimePath)
	if err != nil {
		return err
	}
	runtimeClosed := false
	defer func() {
		if !runtimeClosed {
			_ = runtimeFile.Close()
		}
	}()
	runtimeInfo, err := runtimeFile.Stat()
	if err != nil || !runtimeInfo.Mode().IsRegular() {
		return errors.New("runtime must be a regular file")
	}
	var header [4]byte
	if _, err := runtimeFile.ReadAt(header[:], 0); err != nil || !supportedRuntimeHeader(header) {
		return errors.New("runtime must be an ELF, Mach-O, or PE executable")
	}
	if _, err := helperimage.Locate(runtimeFile, runtimeInfo.Size()); err == nil {
		return errors.New("runtime already has an embedded helper")
	}
	helper, err := os.Open(helperPath)
	if err != nil {
		return err
	}
	defer helper.Close()
	helperInfo, err := helper.Stat()
	if err != nil || !helperInfo.Mode().IsRegular() || helperInfo.Size() <= 0 || helperInfo.Size() > helperimage.MaxBytes {
		return errors.New("helper must be a bounded regular file")
	}
	digest := sha256.New()
	if _, err := io.Copy(digest, helper); err != nil {
		return err
	}
	if hex.EncodeToString(digest.Sum(nil)) != expectedSHA256 {
		return errors.New("helper digest does not match runtime build stamp")
	}
	if _, err := helper.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return atomicfile.Write(runtimePath, runtimeInfo.Mode().Perm(), func(w io.Writer) error {
		if _, err := io.Copy(w, runtimeFile); err != nil {
			return err
		}
		runtimeClosed = true
		if err := runtimeFile.Close(); err != nil {
			return err
		}
		if copied, err := io.Copy(w, helper); err != nil || copied != helperInfo.Size() {
			return fmt.Errorf("copy helper image: %d bytes: %w", copied, err)
		}
		var trailer [helperimage.TrailerSize]byte
		copy(trailer[:], helperimage.Magic)
		binary.LittleEndian.PutUint64(trailer[len(helperimage.Magic):], uint64(helperInfo.Size()))
		if _, err := w.Write(trailer[:]); err != nil {
			return err
		}
		return nil
	})
}

func supportedRuntimeHeader(header [4]byte) bool {
	if header == [4]byte{0x7f, 'E', 'L', 'F'} || header[0] == 'M' && header[1] == 'Z' {
		return true
	}
	// 32/64-bit Mach-O and universal Mach-O, in either byte order.
	switch binary.BigEndian.Uint32(header[:]) {
	case 0xfeedface, 0xcefaedfe, 0xfeedfacf, 0xcffaedfe, 0xcafebabe, 0xbebafeca:
		return true
	default:
		return false
	}
}

func main() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: packhelper RUNTIME HELPER SHA256")
		os.Exit(2)
	}
	if err := pack(os.Args[1], os.Args[2], os.Args[3]); err != nil {
		fmt.Fprintln(os.Stderr, "packhelper:", err)
		os.Exit(1)
	}
}
