//go:build linux && (amd64 || arm64)

// Command vulkan-dmabuf demonstrates 100% pure-Go Wayland wire presentation
// with headless Vulkan DMA-BUF buffers — zero libwayland-client.so, zero
// VK_KHR_wayland_surface, and zero VkSwapchainKHR.
package main

import (
	"fmt"
	"math"
	"os"
	"strings"

	"github.com/ekesti/wlx"
	"github.com/ekesti/wlx/dmabuf"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/proto/wp"
	"github.com/ekesti/wlx/proto/xdg"
	"github.com/ekesti/wlx/wire"
	"golang.org/x/sys/unix"
)

type runStats struct {
	framesPresented int
	explicitSync    bool
	modifier        uint64
	planes          int
	renderNode      string
}

func runDemo(maxFrames int) (runStats, error) {
	conn, err := wire.Connect(wlx.Options{})
	if err != nil {
		return runStats{}, err
	}
	defer conn.Close()

	disp := core.DisplayFromObject(conn.Display())
	reg, err := disp.GetRegistry()
	if err != nil {
		return runStats{}, err
	}

	var compName, wmName, dmName, dmVer, syncName uint32
	reg.SetListener(core.RegistryListener{
		Global: func(name uint32, iface string, version uint32) {
			switch iface {
			case core.CompositorInterface.Name:
				compName = name
			case xdg.WmBaseInterface.Name:
				wmName = name
			case wp.LinuxDmabufV1Interface.Name:
				dmName = name
				dmVer = version
			case wp.LinuxDrmSyncobjManagerV1Interface.Name:
				syncName = name
			}
		},
	})
	if err := conn.Roundtrip(); err != nil {
		return runStats{}, err
	}
	if compName == 0 || wmName == 0 || dmName == 0 || dmVer < 4 {
		return runStats{}, fmt.Errorf("missing required globals (comp=%d wm=%d dmabuf=%d v%d)", compName, wmName, dmName, dmVer)
	}

	compObj, err := reg.Bind(compName, &core.CompositorInterface, 4)
	if err != nil {
		return runStats{}, err
	}
	wmObj, err := reg.Bind(wmName, &xdg.WmBaseInterface, 2)
	if err != nil {
		return runStats{}, err
	}
	dmObj, err := reg.Bind(dmName, &wp.LinuxDmabufV1Interface, 4)
	if err != nil {
		return runStats{}, err
	}
	comp := core.CompositorFromObject(compObj)
	wm := xdg.WmBaseFromObject(wmObj)
	dm := wp.LinuxDmabufV1FromObject(dmObj)
	defer dm.Destroy()
	defer wm.Destroy()

	wm.SetListener(xdg.WmBaseListener{
		Ping: func(serial uint32) { _ = wm.Pong(serial) },
	})

	var syncMgr wp.LinuxDrmSyncobjManagerV1
	if syncName != 0 {
		smObj, serr := reg.Bind(syncName, &wp.LinuxDrmSyncobjManagerV1Interface, 1)
		if serr == nil {
			syncMgr = wp.LinuxDrmSyncobjManagerV1FromObject(smObj)
			defer syncMgr.Destroy()
		}
	}

	fbWatch, err := dmabuf.WatchDefaultFeedback(dm, nil)
	if err != nil {
		return runStats{}, err
	}
	defer fbWatch.Close()

	if err := conn.Roundtrip(); err != nil {
		return runStats{}, err
	}
	fb := fbWatch.Current()
	if fb == nil {
		return runStats{}, fmt.Errorf("no dmabuf feedback received")
	}

	drmNode, err := dmabuf.OpenRenderNodeForDevice(fb.MainDevice)
	if err != nil {
		return runStats{}, err
	}
	defer drmNode.Close()

	// Verify wlx/wire itself did NOT load libwayland-client.so before Vulkan ICD load.
	if maps, err := os.ReadFile("/proc/self/maps"); err == nil && strings.Contains(string(maps), "libwayland-client") {
		return runStats{}, fmt.Errorf("libwayland-client.so unexpectedly loaded before Vulkan ICD init")
	}

	vk, err := newHeadlessVK(fb.MainDevice)
	if err != nil {
		return runStats{}, err
	}
	defer vk.Close()

	surf, err := comp.CreateSurface()
	if err != nil {
		return runStats{}, err
	}
	defer surf.Destroy()

	xdgSurf, err := wm.GetXdgSurface(surf)
	if err != nil {
		return runStats{}, err
	}
	defer xdgSurf.Destroy()

	top, err := xdgSurf.GetToplevel()
	if err != nil {
		return runStats{}, err
	}
	defer top.Destroy()

	_ = top.SetTitle("wlx — pure-Go wire + headless Vulkan DMA-BUF")
	_ = top.SetAppId("dev.ekesti.wlx.vulkan-dmabuf")

	configured := false
	closed := false
	var width, height int32 = 480, 320
	xdgSurf.SetListener(xdg.SurfaceListener{
		Configure: func(serial uint32) {
			_ = xdgSurf.AckConfigure(serial)
			configured = true
		},
	})
	top.SetListener(xdg.ToplevelListener{
		Configure: func(w, h int32, _ []byte) {
			if w > 0 && h > 0 {
				width, height = w, h
			}
		},
		Close: func() { closed = true },
	})

	if err := surf.Commit(); err != nil {
		return runStats{}, err
	}
	for !configured && !closed {
		if err := conn.Roundtrip(); err != nil {
			return runStats{}, err
		}
	}

	dmSurf, err := dmabuf.NewSurface(surf, dm, syncMgr, drmNode)
	if err != nil {
		return runStats{}, err
	}
	defer dmSurf.Close()

	// Allocate 2 GPU DMA-BUF slots (double buffered).
	mods := fb.ModifiersFor(dmabuf.FormatARGB8888, fb.MainDevice)
	const numSlots = 2
	var gpuImgs [numSlots]*gpuImage
	var slots [numSlots]*dmabuf.Slot
	for i := 0; i < numSlots; i++ {
		img, aerr := vk.allocDMABufImage(width, height, dmabuf.FormatARGB8888, vkFormatB8G8R8A8Unorm, mods)
		if aerr != nil {
			return runStats{}, aerr
		}
		defer vk.destroyImage(img)
		sl, rerr := dmSurf.RegisterSlot(img.desc)
		if rerr != nil {
			return runStats{}, rerr
		}
		defer dmSurf.DestroySlot(sl)
		gpuImgs[i] = img
		slots[i] = sl
	}

	stats := runStats{
		explicitSync: dmSurf.ExplicitSync(),
		modifier:     gpuImgs[0].modifier,
		planes:       len(gpuImgs[0].desc.Planes),
		renderNode:   drmNode.Path(),
	}

	for frame := 0; frame < maxFrames && !closed; frame++ {
		idx := frame % numSlots
		waitFD, ready, err := dmSurf.AcquireWaitSyncFile(slots[idx], 0)
		if err != nil {
			return stats, err
		}
		if !ready {
			if err := conn.Roundtrip(); err != nil {
				return stats, err
			}
			waitFD, _, err = dmSurf.AcquireWaitSyncFile(slots[idx], 0)
			if err != nil {
				return stats, err
			}
		}

		t := float64(frame) * 0.15
		r := float32(0.5 + 0.5*math.Sin(t))
		g := float32(0.5 + 0.5*math.Sin(t+2.094))
		b := float32(0.5 + 0.5*math.Sin(t+4.188))

		sigFD, err := vk.renderClear(gpuImgs[idx], r, g, b, 1.0, waitFD)
		if err != nil {
			return stats, err
		}
		err = dmSurf.Present(slots[idx], width, height, sigFD)
		if sigFD >= 0 {
			_ = unix.Close(sigFD)
		}
		if err != nil {
			return stats, err
		}
		if err := conn.Roundtrip(); err != nil {
			return stats, err
		}
		stats.framesPresented++
	}

	return stats, nil
}

func main() {
	stats, err := runDemo(120)
	if err != nil {
		fmt.Fprintf(os.Stderr, "vulkan-dmabuf error: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("presented %d GPU frames over pure-Go wire (explicitSync=%v, node=%s, modifier=%#x, planes=%d)\n",
		stats.framesPresented, stats.explicitSync, stats.renderNode, stats.modifier, stats.planes)
}
