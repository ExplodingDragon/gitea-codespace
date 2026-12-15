// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

// Command tap-probe exchanges Ethernet frames between two user-owned TAPs in
// the lifecycle fixture. It runs inside the Dev Container as the remote user.
package main

import (
	"bytes"
	"errors"
	"log"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

func main() {
	if os.Geteuid() == 0 {
		log.Fatal("TAP probe requires an unprivileged user")
	}
	var taps [2]*os.File
	for i, name := range [...]string{"tap0", "tap1"} {
		file, err := os.OpenFile("/dev/net/tun", os.O_RDWR|unix.O_NONBLOCK, 0)
		if err != nil {
			log.Fatal(err)
		}
		defer file.Close()
		req, err := unix.NewIfreq(name)
		if err != nil {
			log.Fatal(err)
		}
		req.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI)
		if err := unix.IoctlIfreq(int(file.Fd()), unix.TUNSETIFF, req); err != nil {
			log.Fatalf("attach %s: %v", name, err)
		}
		taps[i] = file
	}

	// The bridge starts forwarding once the TAP queue has a carrier. Retry
	// until then and ignore unrelated traffic such as IPv6 neighbor discovery.
	for i, sender := range taps {
		receiver := taps[1-i]
		frame := []byte{
			0x02, 0, 0, 0, 0, byte(2 - i), // destination
			0x02, 0, 0, 0, 0, byte(1 + i), // source
			0x88, 0xb5, // experimental EtherType
		}
		frame = append(frame, "codespace-tap-probe"...)
		deadline := time.Now().Add(5 * time.Second)
		var buf [1500]byte
		for {
			if time.Now().After(deadline) {
				log.Fatalf("no matching Ethernet frame from tap%d to tap%d", i, 1-i)
			}
			if _, err := sender.Write(frame); err != nil {
				log.Fatal(err)
			}
			if err := receiver.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
				log.Fatal(err)
			}
			n, err := receiver.Read(buf[:])
			if errors.Is(err, os.ErrDeadlineExceeded) {
				continue
			}
			if err != nil {
				log.Fatal(err)
			}
			if bytes.Equal(buf[:n], frame) {
				break
			}
		}
	}
}
