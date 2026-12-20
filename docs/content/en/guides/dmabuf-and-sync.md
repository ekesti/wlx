+++
title = "DMA-BUF and Sync"
description = "Present headless Vulkan frames over pure-Go wire using dmabuf.WatchDefaultFeedback, DRM render nodes, and dmabuf.Surface."
+++

# DMA-BUF and Explicit Sync

`ekesti.dev/wlx/dmabuf` provides everything needed to present GPU-rendered Vulkan frames directly over pure-Go `wire`, with zero `libwayland-client.so` and zero `VK_KHR_wayland_surface`. Full runnable code lives in [`examples/vulkan-dmabuf`](https://github.com/ekesti/wlx/blob/main/examples/vulkan-dmabuf/main.go).

## 1. Watch feedback tranches and open the matched DRM render node

`dmabuf.WatchDefaultFeedback` maps the compositor's read-only `format_table` FD, parses `main_device` / `tranche_target_device` (`dev_t`), and tracks preferred modifiers per format:

```go
// Bind zwp_linux_dmabuf_v1 (v4+) and optional wp_linux_drm_syncobj_manager_v1:
dmObj, err := reg.Bind(dmName, &wp.LinuxDmabufV1Interface, min(dmVer, 4))
dm := wp.LinuxDmabufV1FromObject(dmObj)
defer dm.Destroy()

var syncMgr wp.LinuxDrmSyncobjManagerV1
if syncName != 0 {
	if smObj, err := reg.Bind(syncName, &wp.LinuxDrmSyncobjManagerV1Interface, 1); err == nil {
		syncMgr = wp.LinuxDrmSyncobjManagerV1FromObject(smObj)
		defer syncMgr.Destroy()
	}
}

fbWatch, err := dmabuf.WatchDefaultFeedback(dm, nil)
if err != nil {
	log.Fatal(err)
}
defer fbWatch.Close()

if err := conn.Roundtrip(); err != nil {
	log.Fatal(err)
}
fb := fbWatch.Current()

// Open the exact /dev/dri/renderD* matching the compositor's GPU (avoids cross-GPU copies):
targetDev := fb.PreferredDevice()
drmNode, err := dmabuf.OpenRenderNodeForDevice(targetDev)
if err != nil {
	log.Fatal(err)
}
defer drmNode.Close()

// Query allowed DRM format modifiers for ARGB8888 (VK_FORMAT_B8G8R8A8_UNORM):
mods := fb.ModifiersFor(dmabuf.FormatARGB8888, targetDev)
```

## 2. Create `dmabuf.Surface` and register swapchain slots

Allocate your Vulkan images using `VK_IMAGE_TILING_DRM_FORMAT_MODIFIER_EXT` + `VkImageDrmFormatModifierListCreateInfoEXT` with `mods`, export each plane's FD/offset/stride, and register slots on `dmabuf.Surface`:

```go
dmSurf, err := dmabuf.NewSurface(surf, dm, syncMgr, drmNode)
if err != nil {
	log.Fatal(err)
}
defer dmSurf.Close()

slot, err := dmSurf.RegisterSlot(dmabuf.BufferDesc{
	Width:    width,
	Height:   height,
	Format:   dmabuf.FormatARGB8888, // matches VK_FORMAT_B8G8R8A8_UNORM
	Modifier: chosenModifier,
	Planes: []dmabuf.Plane{
		{FD: dmaBufFD, Offset: layout.Offset, Stride: layout.RowPitch},
	},
})
if err != nil {
	log.Fatal(err)
}
defer dmSurf.DestroySlot(slot)
```

## 3. Acquire, render on GPU, and present with explicit sync

`dmabuf.Surface` maintains a dedicated DRM syncobj release timeline per slot. Before rendering into a slot, call `AcquireWaitSyncFile` to obtain a `SYNC_FD` (import into a Vulkan wait semaphore via `vkImportSemaphoreFdKHR`); after submitting GPU work, export a `SYNC_FD` from your Vulkan signal semaphore (`vkGetSemaphoreFdKHR`) and pass it to `Present`:

```go
// 1. Check whether slot is ready and export its compositor release fence as a SYNC_FD:
waitFD, ready, err := dmSurf.AcquireWaitSyncFile(slot, 0)
if err != nil {
	log.Fatal(err)
}
if !ready {
	// Slot still in use by compositor; pick another slot or wait on the Wayland loop.
	return
}

// 2. Render in Vulkan (waits on waitFD on the GPU, signals sigFD when rendering completes):
sigFD, err := renderVulkanFrame(slot, waitFD)
if err != nil {
	dmSurf.CancelAcquire(slot)
	log.Fatal(err)
}

// 3. Attach wl_buffer, set acquire + release syncobj points, damage, and commit:
err = dmSurf.Present(slot, width, height, sigFD)
if sigFD >= 0 {
	_ = unix.Close(sigFD)
}
if err != nil {
	dmSurf.CancelAcquire(slot)
	log.Fatal(err)
}
```

When a compositor does not advertise `wp_linux_drm_syncobj_v1`, `dmabuf.Surface` automatically falls back to Linux 5.20+ `DMA_BUF_IOCTL_IMPORT_SYNC_FILE` / `DMA_BUF_IOCTL_EXPORT_SYNC_FILE` without changing your render loop.

## DRM FourCC <-> Vulkan format reference

DRM FourCC byte order is little-endian reversed relative to Vulkan component names:

| DRM FourCC (`dmabuf.*`) | Vulkan format | Alpha |
| --- | --- | --- |
| `dmabuf.FormatABGR8888` (`AB24`) | `VK_FORMAT_R8G8B8A8_UNORM` | Transparent |
| `dmabuf.FormatARGB8888` (`AR24`) | `VK_FORMAT_B8G8R8A8_UNORM` | Transparent |
| `dmabuf.FormatXBGR8888` (`XB24`) | `VK_FORMAT_R8G8B8A8_UNORM` | Opaque (skips alpha blend) |
| `dmabuf.FormatXRGB8888` (`XR24`) | `VK_FORMAT_B8G8R8A8_UNORM` | Opaque (skips alpha blend) |
