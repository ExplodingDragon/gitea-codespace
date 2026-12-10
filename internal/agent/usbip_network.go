// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/moby/moby/client"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// StartNetworkDelivery delivers VHCI interfaces before lifecycle commands run
// and watches for hotplug and container restarts until StopNetworkDelivery.
// Each move opens the container's current namespace briefly: keeping it open
// between events would prevent the kernel from releasing a stopped container.
func (r *USBIPRuntime) StartNetworkDelivery(ctx context.Context, containerID string) error {
	if !r.Enabled() {
		return nil
	}
	r.networkMu.Lock()
	defer r.networkMu.Unlock()
	if r.networkCancel != nil {
		r.networkCancel()
		<-r.networkDone
	}
	watchCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	api, err := client.New(client.WithHost(DockerHost))
	if err != nil {
		cancel()
		return err
	}
	updates := make(chan netlink.LinkUpdate, 32)
	watchErrors := make(chan error, 1)
	err = netlink.LinkSubscribeWithOptions(updates, watchCtx.Done(), netlink.LinkSubscribeOptions{
		ErrorCallback: func(err error) {
			select {
			case watchErrors <- err:
			default:
			}
		},
	})
	if err != nil {
		cancel()
		_ = api.Close()
		return fmt.Errorf("watch Kata USB network interfaces: %w", err)
	}
	done := make(chan struct{})
	r.networkCancel, r.networkDone = cancel, done
	scan := func(ctx context.Context) {
		links, err := netlink.LinkList()
		if err != nil {
			r.reportEvent(ctx, fmt.Sprintf("Cannot list USB network interfaces: %v", err))
			return
		}
		for _, link := range links {
			r.deliverNetworkLink(ctx, containerID, link)
		}
	}
	// Subscribe before scanning so an interface created during startup is not
	// missed. Docker start events also cover restarts initiated inside the Pod.
	since := time.Now().Format(time.RFC3339Nano)
	scan(ctx)
	go func() {
		defer close(done)
		defer api.Close()
		defer func() {
			cancel()
			// The netlink subscriber can be blocked delivering an update when
			// canceled; draining joins that sender instead of leaking a goroutine.
			for range updates {
			}
		}()
		events := api.Events(watchCtx, client.EventsListOptions{
			Since:   since,
			Filters: make(client.Filters).Add("type", "container").Add("container", containerID).Add("event", "start"),
		})
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-events.Messages:
				scan(watchCtx)
			case err := <-events.Err:
				if watchCtx.Err() == nil {
					r.reportEvent(watchCtx, fmt.Sprintf("USB network delivery stopped: Docker event stream ended: %v", err))
				}
				return
			case err := <-watchErrors:
				if watchCtx.Err() == nil {
					r.reportEvent(watchCtx, fmt.Sprintf("USB network interface notification failed: %v", err))
				}
			case update, ok := <-updates:
				if !ok {
					if watchCtx.Err() == nil {
						r.reportEvent(watchCtx, "USB network delivery stopped: interface event stream ended")
					}
					return
				}
				if update.Header.Type == unix.RTM_NEWLINK {
					r.deliverNetworkLink(watchCtx, containerID, update.Link)
				}
			}
		}
	}()
	return nil
}

func (r *USBIPRuntime) StopNetworkDelivery() {
	if r == nil {
		return
	}
	r.networkMu.Lock()
	defer r.networkMu.Unlock()
	if r.networkCancel != nil {
		r.networkCancel()
		<-r.networkDone
		r.networkCancel, r.networkDone = nil, nil
	}
}

func (r *USBIPRuntime) deliverNetworkLink(ctx context.Context, containerID string, link netlink.Link) {
	device, err := filepath.EvalSymlinks(filepath.Join("/sys/class/net", link.Attrs().Name, "device"))
	if err != nil || !vhciDevicePathPattern.MatchString(device) {
		return
	}
	// Re-read by name because hotplug notifications may outlive their interface.
	current, err := netlink.LinkByName(link.Attrs().Name)
	if err != nil || current.Attrs().Index != link.Attrs().Index {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	namespace, err := containerNetworkNamespace(ctx, containerID)
	if err != nil {
		r.reportEvent(ctx, fmt.Sprintf("USB device %s is connected; network interface %s is awaiting a running Dev Container: %v", device, link.Attrs().Name, err))
		return
	}
	defer namespace.Close()
	source, err := netns.Get()
	if err != nil {
		r.reportEvent(ctx, fmt.Sprintf("Inspect USB network namespace: %v", err))
		return
	}
	sameNamespace := source.Equal(netns.NsHandle(namespace.Fd()))
	_ = source.Close()
	if sameNamespace {
		return
	}
	err = moveUSBNetworkLink(current, int(namespace.Fd()))
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENODEV) || ctx.Err() != nil {
		return
	}
	if err != nil {
		r.reportEvent(ctx, fmt.Sprintf("USB device %s is connected, but network interface %s could not be delivered: %v", device, link.Attrs().Name, err))
		return
	}
	r.reportEvent(ctx, fmt.Sprintf("USB network interface from %s delivered to the Dev Container; configure its address and routes inside the container", device))
}

func moveUSBNetworkLink(link netlink.Link, namespaceFD int) error {
	if err := netlink.LinkSetNsFd(link, namespaceFD); !errors.Is(err, unix.EEXIST) {
		return err
	}
	// Rename and move in one request. The kernel selects a free name in the
	// destination namespace, leaving existing container interfaces untouched.
	name := "usb%d"
	if link.Attrs().EncapType == "can" {
		name = "can%d"
	}
	request := nl.NewNetlinkRequest(unix.RTM_NEWLINK, unix.NLM_F_ACK)
	message := nl.NewIfInfomsg(unix.AF_UNSPEC)
	message.Index = int32(link.Attrs().Index)
	request.AddData(message)
	request.AddData(nl.NewRtAttr(unix.IFLA_NET_NS_FD, nl.Uint32Attr(uint32(namespaceFD))))
	request.AddData(nl.NewRtAttr(unix.IFLA_IFNAME, nl.ZeroTerminated(name)))
	_, err := request.Execute(unix.NETLINK_ROUTE, 0)
	return err
}
