//go:build linux && (amd64 || arm64)

package main

import (
	"fmt"
	"runtime"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ekesti/wlx/dmabuf"
	"golang.org/x/sys/unix"
)

// Minimal Vulkan 1.2 + Linux DMA-BUF / SYNC_FD C ABI definitions (no WSI, no swapchain).
const (
	vkSuccess = 0

	vkStructureTypeApplicationInfo                         = 0
	vkStructureTypeInstanceCreateInfo                      = 1
	vkStructureTypeDeviceQueueCreateInfo                   = 2
	vkStructureTypeDeviceCreateInfo                        = 3
	vkStructureTypeSubmitInfo                              = 4
	vkStructureTypeMemoryAllocateInfo                      = 5
	vkStructureTypeSemaphoreCreateInfo                     = 9
	vkStructureTypeImageCreateInfo                         = 14
	vkStructureTypeCommandPoolCreateInfo                   = 39
	vkStructureTypeCommandBufferAllocateInfo               = 40
	vkStructureTypeCommandBufferBeginInfo                  = 42
	vkStructureTypeImageMemoryBarrier                      = 45
	vkStructureTypePhysicalDeviceProperties2               = 1000059001
	vkStructureTypeFormatProperties2                       = 1000059002
	vkStructureTypeExternalMemoryImageCreateInfo           = 1000072001
	vkStructureTypeExportMemoryAllocateInfo                = 1000072002
	vkStructureTypeMemoryGetFdInfoKHR                      = 1000074002
	vkStructureTypeExportSemaphoreCreateInfo               = 1000077000
	vkStructureTypeImportSemaphoreFdInfoKHR                = 1000079000
	vkStructureTypeSemaphoreGetFdInfoKHR                   = 1000079001
	vkStructureTypeMemoryDedicatedAllocateInfo             = 1000127001
	vkStructureTypeDrmFormatModifierPropertiesListEXT      = 1000158000
	vkStructureTypeImageDrmFormatModifierListCreateInfoEXT = 1000158003
	vkStructureTypeImageDrmFormatModifierPropertiesEXT     = 1000158005
	vkStructureTypePhysicalDeviceDrmPropertiesEXT          = 1000353000

	vkFormatB8G8R8A8Unorm = 44 // matches DRM_FORMAT_ARGB8888 / XRGB8888

	vkImageType2D                       = 1
	vkImageTilingDrmFormatModifierEXT   = 1000158000
	vkImageUsageTransferDstBit          = 0x00000002
	vkSharingModeExclusive              = 0
	vkImageLayoutUndefined              = 0
	vkImageLayoutGeneral                = 1
	vkImageLayoutTransferDstOptimal     = 7
	vkImageAspectColorBit               = 0x00000001
	vkImageAspectMemoryPlane0BitEXT     = 0x00000080
	vkFormatFeatureTransferDstBit       = 0x00004000
	vkExternalMemoryHandleTypeDMABufEXT = 0x00000200
	vkExternalSemaphoreHandleTypeSyncFD = 0x00000010
	vkSemaphoreImportTemporaryBit       = 0x00000001
	vkMemoryPropertyDeviceLocalBit      = 0x00000001
	vkQueueGraphicsBit                  = 0x00000001
	vkQueueFamilyIgnored                = ^uint32(0)
	vkCommandPoolCreateResetCB          = 0x00000002
	vkCommandBufferLevelPrimary         = 0
	vkCommandBufferUsageOneTimeSubmit   = 0x00000001
	vkPipelineStageTopOfPipeBit         = 0x00000001
	vkPipelineStageTransferBit          = 0x00001000
	vkPipelineStageBottomOfPipeBit      = 0x00002000
	vkAccessTransferWriteBit            = 0x00001000
	vkAccessMemoryReadBit               = 0x00008000
)

type vkApplicationInfo struct {
	sType              uint32
	_                  uint32
	pNext              unsafe.Pointer
	pApplicationName   *byte
	applicationVersion uint32
	_                  uint32
	pEngineName        *byte
	engineVersion      uint32
	apiVersion         uint32
}

type vkInstanceCreateInfo struct {
	sType                   uint32
	_                       uint32
	pNext                   unsafe.Pointer
	flags                   uint32
	_                       uint32
	pApplicationInfo        *vkApplicationInfo
	enabledLayerCount       uint32
	_                       uint32
	ppEnabledLayerNames     **byte
	enabledExtensionCount   uint32
	_                       uint32
	ppEnabledExtensionNames **byte
}

type vkPhysicalDeviceProperties2 struct {
	sType      uint32
	_          uint32
	pNext      unsafe.Pointer
	properties [824]byte // VkPhysicalDeviceProperties (824 bytes on 64-bit)
}

type vkPhysicalDeviceDrmPropertiesEXT struct {
	sType        uint32
	_            uint32
	pNext        unsafe.Pointer
	hasPrimary   uint32
	hasRender    uint32
	primaryMajor int64
	primaryMinor int64
	renderMajor  int64
	renderMinor  int64
}

type vkQueueFamilyProperties struct {
	queueFlags                  uint32
	queueCount                  uint32
	timestampValidBits          uint32
	minImageTransferGranularity [3]uint32
}

type vkDeviceQueueCreateInfo struct {
	sType            uint32
	_                uint32
	pNext            unsafe.Pointer
	flags            uint32
	queueFamilyIndex uint32
	queueCount       uint32
	_                uint32
	pQueuePriorities *float32
}

type vkDeviceCreateInfo struct {
	sType                   uint32
	_                       uint32
	pNext                   unsafe.Pointer
	flags                   uint32
	queueCreateInfoCount    uint32
	pQueueCreateInfos       *vkDeviceQueueCreateInfo
	enabledLayerCount       uint32
	_                       uint32
	ppEnabledLayerNames     **byte
	enabledExtensionCount   uint32
	_                       uint32
	ppEnabledExtensionNames **byte
	pEnabledFeatures        unsafe.Pointer
}

type vkFormatProperties2 struct {
	sType           uint32
	_               uint32
	pNext           unsafe.Pointer
	linearFeatures  uint32
	optimalFeatures uint32
	bufferFeatures  uint32
	_               uint32
}

type vkDrmFormatModifierPropertiesEXT struct {
	modifier       uint64
	planeCount     uint32
	tilingFeatures uint32
}

type vkDrmFormatModifierPropertiesListEXT struct {
	sType      uint32
	_          uint32
	pNext      unsafe.Pointer
	count      uint32
	_          uint32
	properties *vkDrmFormatModifierPropertiesEXT
}

type vkExternalMemoryImageCreateInfo struct {
	sType       uint32
	_           uint32
	pNext       unsafe.Pointer
	handleTypes uint32
	_           uint32
}

type vkImageDrmFormatModifierListCreateInfoEXT struct {
	sType     uint32
	_         uint32
	pNext     unsafe.Pointer
	count     uint32
	_         uint32
	modifiers *uint64
}

type vkImageCreateInfo struct {
	sType                 uint32
	_                     uint32
	pNext                 unsafe.Pointer
	flags                 uint32
	imageType             uint32
	format                uint32
	extent                [3]uint32
	mipLevels             uint32
	arrayLayers           uint32
	samples               uint32
	tiling                uint32
	usage                 uint32
	sharingMode           uint32
	queueFamilyIndexCount uint32
	_                     uint32
	pQueueFamilyIndices   *uint32
	initialLayout         uint32
	_                     uint32
}

type vkImageDrmFormatModifierPropertiesEXT struct {
	sType    uint32
	_        uint32
	pNext    unsafe.Pointer
	modifier uint64
}

type vkImageSubresource struct {
	aspectMask uint32
	mipLevel   uint32
	arrayLayer uint32
}

type vkSubresourceLayout struct {
	offset     uint64
	size       uint64
	rowPitch   uint64
	arrayPitch uint64
	depthPitch uint64
}

type vkMemoryRequirements struct {
	size           uint64
	alignment      uint64
	memoryTypeBits uint32
	_              uint32
}

type vkPhysicalDeviceMemoryProperties struct {
	memoryTypeCount uint32
	memoryTypes     [32]struct {
		propertyFlags uint32
		heapIndex     uint32
	}
	memoryHeapCount uint32
	_               uint32
	memoryHeaps     [16]struct {
		size  uint64
		flags uint32
		_     uint32
	}
}

type vkExportMemoryAllocateInfo struct {
	sType       uint32
	_           uint32
	pNext       unsafe.Pointer
	handleTypes uint32
	_           uint32
}

type vkMemoryDedicatedAllocateInfo struct {
	sType  uint32
	_      uint32
	pNext  unsafe.Pointer
	image  uint64
	buffer uint64
}

type vkMemoryAllocateInfo struct {
	sType           uint32
	_               uint32
	pNext           unsafe.Pointer
	allocationSize  uint64
	memoryTypeIndex uint32
	_               uint32
}

type vkMemoryGetFdInfoKHR struct {
	sType      uint32
	_          uint32
	pNext      unsafe.Pointer
	memory     uint64
	handleType uint32
	_          uint32
}

type vkExportSemaphoreCreateInfo struct {
	sType       uint32
	_           uint32
	pNext       unsafe.Pointer
	handleTypes uint32
	_           uint32
}

type vkSemaphoreCreateInfo struct {
	sType uint32
	_     uint32
	pNext unsafe.Pointer
	flags uint32
	_     uint32
}

type vkSemaphoreGetFdInfoKHR struct {
	sType      uint32
	_          uint32
	pNext      unsafe.Pointer
	semaphore  uint64
	handleType uint32
	_          uint32
}

type vkImportSemaphoreFdInfoKHR struct {
	sType      uint32
	_          uint32
	pNext      unsafe.Pointer
	semaphore  uint64
	flags      uint32
	handleType uint32
	fd         int32
	_          uint32
}

type vkCommandPoolCreateInfo struct {
	sType            uint32
	_                uint32
	pNext            unsafe.Pointer
	flags            uint32
	queueFamilyIndex uint32
}

type vkCommandBufferAllocateInfo struct {
	sType              uint32
	_                  uint32
	pNext              unsafe.Pointer
	commandPool        uint64
	level              uint32
	commandBufferCount uint32
}

type vkCommandBufferBeginInfo struct {
	sType            uint32
	_                uint32
	pNext            unsafe.Pointer
	flags            uint32
	_                uint32
	pInheritanceInfo unsafe.Pointer
}

type vkImageSubresourceRange struct {
	aspectMask     uint32
	baseMipLevel   uint32
	levelCount     uint32
	baseArrayLayer uint32
	layerCount     uint32
}

type vkImageMemoryBarrier struct {
	sType               uint32
	_                   uint32
	pNext               unsafe.Pointer
	srcAccessMask       uint32
	dstAccessMask       uint32
	oldLayout           uint32
	newLayout           uint32
	srcQueueFamilyIndex uint32
	dstQueueFamilyIndex uint32
	image               uint64
	subresourceRange    vkImageSubresourceRange
}

type vkSubmitInfo struct {
	sType                uint32
	_                    uint32
	pNext                unsafe.Pointer
	waitSemaphoreCount   uint32
	_                    uint32
	pWaitSemaphores      *uint64
	pWaitDstStageMask    *uint32
	commandBufferCount   uint32
	_                    uint32
	pCommandBuffers      *uintptr
	signalSemaphoreCount uint32
	_                    uint32
	pSignalSemaphores    *uint64
}

type headlessVK struct {
	inst        uintptr
	physDev     uintptr
	dev         uintptr
	queue       uintptr
	queueFamily uint32
	cmdPool     uint64
	cmdBuf      uintptr
	waitSem     uint64
	signalSem   uint64

	// Resolved Vulkan function pointers.
	fnGetInstanceProcAddr            uintptr
	fnGetDeviceProcAddr              uintptr
	fnDestroyInstance                uintptr
	fnEnumeratePhysicalDevices       uintptr
	fnGetPhysicalDeviceProperties2   uintptr
	fnGetPhysicalDeviceFormatProps2  uintptr
	fnGetPhysicalDeviceMemProps      uintptr
	fnGetPhysicalDeviceQueueFamilies uintptr
	fnCreateDevice                   uintptr
	fnDestroyDevice                  uintptr
	fnGetDeviceQueue                 uintptr
	fnDeviceWaitIdle                 uintptr
	fnCreateImage                    uintptr
	fnDestroyImage                   uintptr
	fnGetImageMemoryRequirements     uintptr
	fnGetImageSubresourceLayout      uintptr
	fnGetImageDrmFormatModifierProps uintptr
	fnAllocateMemory                 uintptr
	fnFreeMemory                     uintptr
	fnBindImageMemory                uintptr
	fnGetMemoryFdKHR                 uintptr
	fnCreateSemaphore                uintptr
	fnDestroySemaphore               uintptr
	fnGetSemaphoreFdKHR              uintptr
	fnImportSemaphoreFdKHR           uintptr
	fnCreateCommandPool              uintptr
	fnDestroyCommandPool             uintptr
	fnAllocateCommandBuffers         uintptr
	fnResetCommandBuffer             uintptr
	fnBeginCommandBuffer             uintptr
	fnEndCommandBuffer               uintptr
	fnCmdPipelineBarrier             uintptr
	fnCmdClearColorImage             uintptr
	fnQueueSubmit                    uintptr
}

type gpuImage struct {
	image    uint64
	mem      uint64
	dmabufFD int
	modifier uint64
	desc     dmabuf.BufferDesc
}

func cstr(s string) []byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return b
}

func pinPtr[T any](p *runtime.Pinner, v *T) uintptr {
	p.Pin(v)
	return uintptr(unsafe.Pointer(v))
}

func vkCall(fn uintptr, args ...uintptr) int32 {
	r, _, _ := purego.SyscallN(fn, args...)
	return int32(r)
}

func (vk *headlessVK) waitIdle() {
	if vk != nil && vk.dev != 0 && vk.fnDeviceWaitIdle != 0 {
		vkCall(vk.fnDeviceWaitIdle, vk.dev)
	}
}

func newHeadlessVK(targetDev dmabuf.DevID) (*headlessVK, error) {
	lib, err := purego.Dlopen("libvulkan.so.1", purego.RTLD_LAZY|purego.RTLD_LOCAL)
	if err != nil {
		return nil, fmt.Errorf("dlopen libvulkan.so.1: %w", err)
	}
	gipa, err := purego.Dlsym(lib, "vkGetInstanceProcAddr")
	if err != nil {
		return nil, fmt.Errorf("dlsym vkGetInstanceProcAddr: %w", err)
	}

	var pin runtime.Pinner
	defer pin.Unpin()

	vk := &headlessVK{fnGetInstanceProcAddr: gipa}
	loadInst := func(inst uintptr, name string) (uintptr, error) {
		cs := cstr(name)
		var p runtime.Pinner
		p.Pin(&cs[0])
		r, _, _ := purego.SyscallN(gipa, inst, uintptr(unsafe.Pointer(&cs[0])))
		p.Unpin()
		if r == 0 {
			return 0, fmt.Errorf("missing Vulkan instance proc %s", name)
		}
		return r, nil
	}

	fnCreateInstance, err := loadInst(0, "vkCreateInstance")
	if err != nil {
		return nil, err
	}

	appName := cstr("wlx-vulkan-dmabuf")
	pin.Pin(&appName[0])
	appInfo := vkApplicationInfo{
		sType:            vkStructureTypeApplicationInfo,
		pApplicationName: &appName[0],
		apiVersion:       (1 << 22) | (2 << 12), // Vulkan 1.2
	}
	pin.Pin(&appInfo)
	ici := vkInstanceCreateInfo{
		sType:            vkStructureTypeInstanceCreateInfo,
		pApplicationInfo: &appInfo,
	}
	if res := vkCall(fnCreateInstance, pinPtr(&pin, &ici), 0, pinPtr(&pin, &vk.inst)); res != vkSuccess {
		return nil, fmt.Errorf("vkCreateInstance failed: %d", res)
	}

	for _, item := range []struct {
		dst  *uintptr
		name string
	}{
		{&vk.fnGetDeviceProcAddr, "vkGetDeviceProcAddr"},
		{&vk.fnDestroyInstance, "vkDestroyInstance"},
		{&vk.fnEnumeratePhysicalDevices, "vkEnumeratePhysicalDevices"},
		{&vk.fnGetPhysicalDeviceProperties2, "vkGetPhysicalDeviceProperties2"},
		{&vk.fnGetPhysicalDeviceFormatProps2, "vkGetPhysicalDeviceFormatProperties2"},
		{&vk.fnGetPhysicalDeviceMemProps, "vkGetPhysicalDeviceMemoryProperties"},
		{&vk.fnGetPhysicalDeviceQueueFamilies, "vkGetPhysicalDeviceQueueFamilyProperties"},
		{&vk.fnCreateDevice, "vkCreateDevice"},
	} {
		fn, lerr := loadInst(vk.inst, item.name)
		if lerr != nil {
			vk.Close()
			return nil, lerr
		}
		*item.dst = fn
	}

	// Pick physical device matching Wayland main_device via VK_EXT_physical_device_drm.
	var devCount uint32
	if res := vkCall(vk.fnEnumeratePhysicalDevices, vk.inst, pinPtr(&pin, &devCount), 0); res != vkSuccess || devCount == 0 {
		vk.Close()
		return nil, fmt.Errorf("no Vulkan physical devices (res=%d count=%d)", res, devCount)
	}
	physDevs := make([]uintptr, devCount)
	if res := vkCall(vk.fnEnumeratePhysicalDevices, vk.inst, pinPtr(&pin, &devCount), pinPtr(&pin, &physDevs[0])); res != vkSuccess {
		vk.Close()
		return nil, fmt.Errorf("vkEnumeratePhysicalDevices: %d", res)
	}

	vk.physDev = physDevs[0]
	if targetDev != 0 {
		wantMaj, wantMin := int64(targetDev.Major()), int64(targetDev.Minor())
		for _, pd := range physDevs {
			drmProps := vkPhysicalDeviceDrmPropertiesEXT{sType: vkStructureTypePhysicalDeviceDrmPropertiesEXT}
			pin.Pin(&drmProps)
			props2 := vkPhysicalDeviceProperties2{
				sType: vkStructureTypePhysicalDeviceProperties2,
				pNext: unsafe.Pointer(&drmProps),
			}
			vkCall(vk.fnGetPhysicalDeviceProperties2, pd, pinPtr(&pin, &props2))
			if (drmProps.hasRender != 0 && drmProps.renderMajor == wantMaj && drmProps.renderMinor == wantMin) ||
				(drmProps.hasPrimary != 0 && drmProps.primaryMajor == wantMaj && drmProps.primaryMinor == wantMin) {
				vk.physDev = pd
				break
			}
		}
	}

	// Find graphics queue family.
	var qfCount uint32
	vkCall(vk.fnGetPhysicalDeviceQueueFamilies, vk.physDev, pinPtr(&pin, &qfCount), 0)
	qfs := make([]vkQueueFamilyProperties, qfCount)
	vkCall(vk.fnGetPhysicalDeviceQueueFamilies, vk.physDev, pinPtr(&pin, &qfCount), pinPtr(&pin, &qfs[0]))
	foundQF := false
	for i, qf := range qfs {
		if qf.queueFlags&vkQueueGraphicsBit != 0 {
			vk.queueFamily = uint32(i)
			foundQF = true
			break
		}
	}
	if !foundQF {
		vk.Close()
		return nil, fmt.Errorf("no Vulkan graphics queue family found")
	}

	// Create headless logical device with DMA-BUF + DRM format modifier + SYNC_FD extensions.
	extNames := [][]byte{
		cstr("VK_KHR_external_memory_fd"),
		cstr("VK_EXT_external_memory_dma_buf"),
		cstr("VK_EXT_image_drm_format_modifier"),
		cstr("VK_KHR_external_semaphore_fd"),
	}
	extPtrs := make([]*byte, len(extNames))
	for i := range extNames {
		pin.Pin(&extNames[i][0])
		extPtrs[i] = &extNames[i][0]
	}
	pin.Pin(&extPtrs[0])
	prio := float32(1.0)
	pin.Pin(&prio)
	qci := vkDeviceQueueCreateInfo{
		sType:            vkStructureTypeDeviceQueueCreateInfo,
		queueFamilyIndex: vk.queueFamily,
		queueCount:       1,
		pQueuePriorities: &prio,
	}
	pin.Pin(&qci)
	dci := vkDeviceCreateInfo{
		sType:                   vkStructureTypeDeviceCreateInfo,
		queueCreateInfoCount:    1,
		pQueueCreateInfos:       &qci,
		enabledExtensionCount:   uint32(len(extPtrs)),
		ppEnabledExtensionNames: &extPtrs[0],
	}
	if res := vkCall(vk.fnCreateDevice, vk.physDev, pinPtr(&pin, &dci), 0, pinPtr(&pin, &vk.dev)); res != vkSuccess {
		vk.Close()
		return nil, fmt.Errorf("vkCreateDevice (dmabuf extensions) failed: %d", res)
	}

	loadDev := func(name string) (uintptr, error) {
		cs := cstr(name)
		var p runtime.Pinner
		p.Pin(&cs[0])
		r, _, _ := purego.SyscallN(vk.fnGetDeviceProcAddr, vk.dev, uintptr(unsafe.Pointer(&cs[0])))
		p.Unpin()
		if r == 0 {
			return 0, fmt.Errorf("missing Vulkan device proc %s", name)
		}
		return r, nil
	}
	for _, item := range []struct {
		dst  *uintptr
		name string
	}{
		{&vk.fnDestroyDevice, "vkDestroyDevice"},
		{&vk.fnGetDeviceQueue, "vkGetDeviceQueue"},
		{&vk.fnDeviceWaitIdle, "vkDeviceWaitIdle"},
		{&vk.fnCreateImage, "vkCreateImage"},
		{&vk.fnDestroyImage, "vkDestroyImage"},
		{&vk.fnGetImageMemoryRequirements, "vkGetImageMemoryRequirements"},
		{&vk.fnGetImageSubresourceLayout, "vkGetImageSubresourceLayout"},
		{&vk.fnGetImageDrmFormatModifierProps, "vkGetImageDrmFormatModifierPropertiesEXT"},
		{&vk.fnAllocateMemory, "vkAllocateMemory"},
		{&vk.fnFreeMemory, "vkFreeMemory"},
		{&vk.fnBindImageMemory, "vkBindImageMemory"},
		{&vk.fnGetMemoryFdKHR, "vkGetMemoryFdKHR"},
		{&vk.fnCreateSemaphore, "vkCreateSemaphore"},
		{&vk.fnDestroySemaphore, "vkDestroySemaphore"},
		{&vk.fnGetSemaphoreFdKHR, "vkGetSemaphoreFdKHR"},
		{&vk.fnImportSemaphoreFdKHR, "vkImportSemaphoreFdKHR"},
		{&vk.fnCreateCommandPool, "vkCreateCommandPool"},
		{&vk.fnDestroyCommandPool, "vkDestroyCommandPool"},
		{&vk.fnAllocateCommandBuffers, "vkAllocateCommandBuffers"},
		{&vk.fnResetCommandBuffer, "vkResetCommandBuffer"},
		{&vk.fnBeginCommandBuffer, "vkBeginCommandBuffer"},
		{&vk.fnEndCommandBuffer, "vkEndCommandBuffer"},
		{&vk.fnCmdPipelineBarrier, "vkCmdPipelineBarrier"},
		{&vk.fnCmdClearColorImage, "vkCmdClearColorImage"},
		{&vk.fnQueueSubmit, "vkQueueSubmit"},
	} {
		fn, lerr := loadDev(item.name)
		if lerr != nil {
			vk.Close()
			return nil, lerr
		}
		*item.dst = fn
	}

	vkCall(vk.fnGetDeviceQueue, vk.dev, uintptr(vk.queueFamily), 0, pinPtr(&pin, &vk.queue))

	cpci := vkCommandPoolCreateInfo{
		sType:            vkStructureTypeCommandPoolCreateInfo,
		flags:            vkCommandPoolCreateResetCB,
		queueFamilyIndex: vk.queueFamily,
	}
	if res := vkCall(vk.fnCreateCommandPool, vk.dev, pinPtr(&pin, &cpci), 0, pinPtr(&pin, &vk.cmdPool)); res != vkSuccess {
		vk.Close()
		return nil, fmt.Errorf("vkCreateCommandPool: %d", res)
	}
	cbai := vkCommandBufferAllocateInfo{
		sType:              vkStructureTypeCommandBufferAllocateInfo,
		commandPool:        vk.cmdPool,
		level:              vkCommandBufferLevelPrimary,
		commandBufferCount: 1,
	}
	if res := vkCall(vk.fnAllocateCommandBuffers, vk.dev, pinPtr(&pin, &cbai), pinPtr(&pin, &vk.cmdBuf)); res != vkSuccess {
		vk.Close()
		return nil, fmt.Errorf("vkAllocateCommandBuffers: %d", res)
	}

	// Create wait & exportable SYNC_FD signal semaphores.
	sciWait := vkSemaphoreCreateInfo{sType: vkStructureTypeSemaphoreCreateInfo}
	if res := vkCall(vk.fnCreateSemaphore, vk.dev, pinPtr(&pin, &sciWait), 0, pinPtr(&pin, &vk.waitSem)); res != vkSuccess {
		vk.Close()
		return nil, fmt.Errorf("vkCreateSemaphore(wait): %d", res)
	}
	expSem := vkExportSemaphoreCreateInfo{
		sType:       vkStructureTypeExportSemaphoreCreateInfo,
		handleTypes: vkExternalSemaphoreHandleTypeSyncFD,
	}
	pin.Pin(&expSem)
	sciSig := vkSemaphoreCreateInfo{
		sType: vkStructureTypeSemaphoreCreateInfo,
		pNext: unsafe.Pointer(&expSem),
	}
	if res := vkCall(vk.fnCreateSemaphore, vk.dev, pinPtr(&pin, &sciSig), 0, pinPtr(&pin, &vk.signalSem)); res != vkSuccess {
		vk.Close()
		return nil, fmt.Errorf("vkCreateSemaphore(signal): %d", res)
	}

	return vk, nil
}

func (vk *headlessVK) supportedModifiers(vkFmt uint32, compositorMods []uint64) ([]uint64, map[uint64]uint32) {
	var pin runtime.Pinner
	defer pin.Unpin()

	list := vkDrmFormatModifierPropertiesListEXT{sType: vkStructureTypeDrmFormatModifierPropertiesListEXT}
	pin.Pin(&list)
	fp2 := vkFormatProperties2{
		sType: vkStructureTypeFormatProperties2,
		pNext: unsafe.Pointer(&list),
	}
	vkCall(vk.fnGetPhysicalDeviceFormatProps2, vk.physDev, uintptr(vkFmt), pinPtr(&pin, &fp2))
	if list.count == 0 {
		return nil, nil
	}
	props := make([]vkDrmFormatModifierPropertiesEXT, list.count)
	pin.Pin(&props[0])
	list.properties = &props[0]
	vkCall(vk.fnGetPhysicalDeviceFormatProps2, vk.physDev, uintptr(vkFmt), pinPtr(&pin, &fp2))

	planesByMod := make(map[uint64]uint32, len(props))
	for _, p := range props {
		if p.tilingFeatures&vkFormatFeatureTransferDstBit != 0 {
			planesByMod[p.modifier] = p.planeCount
		}
	}
	var usable []uint64
	for _, m := range compositorMods {
		if _, ok := planesByMod[m]; ok {
			usable = append(usable, m)
		}
	}
	return usable, planesByMod
}

func (vk *headlessVK) allocDMABufImage(width, height int32, drmFmt uint32, vkFmt uint32, compositorMods []uint64) (*gpuImage, error) {
	usableMods, planesByMod := vk.supportedModifiers(vkFmt, compositorMods)
	if len(usableMods) == 0 {
		return nil, fmt.Errorf("no common DRM modifiers between compositor and Vulkan for format %s", dmabuf.FormatName(drmFmt))
	}

	var pin runtime.Pinner
	defer pin.Unpin()

	extImg := vkExternalMemoryImageCreateInfo{
		sType:       vkStructureTypeExternalMemoryImageCreateInfo,
		handleTypes: vkExternalMemoryHandleTypeDMABufEXT,
	}
	pin.Pin(&extImg)
	pin.Pin(&usableMods[0])
	modList := vkImageDrmFormatModifierListCreateInfoEXT{
		sType:     vkStructureTypeImageDrmFormatModifierListCreateInfoEXT,
		pNext:     unsafe.Pointer(&extImg),
		count:     uint32(len(usableMods)),
		modifiers: &usableMods[0],
	}
	pin.Pin(&modList)
	ici := vkImageCreateInfo{
		sType:         vkStructureTypeImageCreateInfo,
		pNext:         unsafe.Pointer(&modList),
		imageType:     vkImageType2D,
		format:        vkFmt,
		extent:        [3]uint32{uint32(width), uint32(height), 1},
		mipLevels:     1,
		arrayLayers:   1,
		samples:       1,
		tiling:        vkImageTilingDrmFormatModifierEXT,
		usage:         vkImageUsageTransferDstBit,
		sharingMode:   vkSharingModeExclusive,
		initialLayout: vkImageLayoutUndefined,
	}

	var img uint64
	if res := vkCall(vk.fnCreateImage, vk.dev, pinPtr(&pin, &ici), 0, pinPtr(&pin, &img)); res != vkSuccess {
		return nil, fmt.Errorf("vkCreateImage(DRM_FORMAT_MODIFIER): %d", res)
	}

	var req vkMemoryRequirements
	vkCall(vk.fnGetImageMemoryRequirements, vk.dev, uintptr(img), pinPtr(&pin, &req))

	var memProps vkPhysicalDeviceMemoryProperties
	vkCall(vk.fnGetPhysicalDeviceMemProps, vk.physDev, pinPtr(&pin, &memProps))
	memTypeIdx := ^uint32(0)
	for i := uint32(0); i < memProps.memoryTypeCount; i++ {
		if (req.memoryTypeBits&(1<<i)) != 0 && (memProps.memoryTypes[i].propertyFlags&vkMemoryPropertyDeviceLocalBit) != 0 {
			memTypeIdx = i
			break
		}
	}
	if memTypeIdx == ^uint32(0) {
		for i := uint32(0); i < memProps.memoryTypeCount; i++ {
			if (req.memoryTypeBits & (1 << i)) != 0 {
				memTypeIdx = i
				break
			}
		}
	}

	if memTypeIdx == ^uint32(0) {
		vkCall(vk.fnDestroyImage, vk.dev, uintptr(img), 0)
		return nil, fmt.Errorf("no compatible Vulkan memory type for bits %#x", req.memoryTypeBits)
	}

	ded := vkMemoryDedicatedAllocateInfo{
		sType: vkStructureTypeMemoryDedicatedAllocateInfo,
		image: img,
	}
	pin.Pin(&ded)
	exp := vkExportMemoryAllocateInfo{
		sType:       vkStructureTypeExportMemoryAllocateInfo,
		pNext:       unsafe.Pointer(&ded),
		handleTypes: vkExternalMemoryHandleTypeDMABufEXT,
	}
	pin.Pin(&exp)
	mai := vkMemoryAllocateInfo{
		sType:           vkStructureTypeMemoryAllocateInfo,
		pNext:           unsafe.Pointer(&exp),
		allocationSize:  req.size,
		memoryTypeIndex: memTypeIdx,
	}
	var mem uint64
	if res := vkCall(vk.fnAllocateMemory, vk.dev, pinPtr(&pin, &mai), 0, pinPtr(&pin, &mem)); res != vkSuccess {
		vkCall(vk.fnDestroyImage, vk.dev, uintptr(img), 0)
		return nil, fmt.Errorf("vkAllocateMemory(dmabuf): %d", res)
	}
	if res := vkCall(vk.fnBindImageMemory, vk.dev, uintptr(img), uintptr(mem), 0); res != vkSuccess {
		vkCall(vk.fnFreeMemory, vk.dev, uintptr(mem), 0)
		vkCall(vk.fnDestroyImage, vk.dev, uintptr(img), 0)
		return nil, fmt.Errorf("vkBindImageMemory: %d", res)
	}

	// Query which modifier the driver picked and per-plane offsets/pitches.
	modProps := vkImageDrmFormatModifierPropertiesEXT{sType: vkStructureTypeImageDrmFormatModifierPropertiesEXT}
	if res := vkCall(vk.fnGetImageDrmFormatModifierProps, vk.dev, uintptr(img), pinPtr(&pin, &modProps)); res != vkSuccess {
		vkCall(vk.fnFreeMemory, vk.dev, uintptr(mem), 0)
		vkCall(vk.fnDestroyImage, vk.dev, uintptr(img), 0)
		return nil, fmt.Errorf("vkGetImageDrmFormatModifierPropertiesEXT: %d", res)
	}

	getFD := vkMemoryGetFdInfoKHR{
		sType:      vkStructureTypeMemoryGetFdInfoKHR,
		memory:     mem,
		handleType: vkExternalMemoryHandleTypeDMABufEXT,
	}
	var dmaFD int32 = -1
	if res := vkCall(vk.fnGetMemoryFdKHR, vk.dev, pinPtr(&pin, &getFD), pinPtr(&pin, &dmaFD)); res != vkSuccess || dmaFD < 0 {
		vkCall(vk.fnFreeMemory, vk.dev, uintptr(mem), 0)
		vkCall(vk.fnDestroyImage, vk.dev, uintptr(img), 0)
		return nil, fmt.Errorf("vkGetMemoryFdKHR: %d", res)
	}

	planeCount := planesByMod[modProps.modifier]
	if planeCount == 0 {
		planeCount = 1
	}
	planes := make([]dmabuf.Plane, planeCount)
	for p := uint32(0); p < planeCount; p++ {
		sub := vkImageSubresource{aspectMask: vkImageAspectMemoryPlane0BitEXT << p}
		var layout vkSubresourceLayout
		vkCall(vk.fnGetImageSubresourceLayout, vk.dev, uintptr(img), pinPtr(&pin, &sub), pinPtr(&pin, &layout))
		planes[p] = dmabuf.Plane{
			FD:     int(dmaFD),
			Offset: uint32(layout.offset),
			Stride: uint32(layout.rowPitch),
		}
	}

	return &gpuImage{
		image:    img,
		mem:      mem,
		dmabufFD: int(dmaFD),
		modifier: modProps.modifier,
		desc: dmabuf.BufferDesc{
			Width:    width,
			Height:   height,
			Format:   drmFmt,
			Modifier: modProps.modifier,
			Planes:   planes,
		},
	}, nil
}

func (vk *headlessVK) destroyImage(g *gpuImage) {
	if g == nil {
		return
	}
	if g.dmabufFD >= 0 {
		_ = unix.Close(g.dmabufFD)
		g.dmabufFD = -1
	}
	if g.image != 0 {
		vkCall(vk.fnDestroyImage, vk.dev, uintptr(g.image), 0)
		g.image = 0
	}
	if g.mem != 0 {
		vkCall(vk.fnFreeMemory, vk.dev, uintptr(g.mem), 0)
		g.mem = 0
	}
}

// renderClear clears g to RGBA and returns an exported SYNC_FD (or -1 if already signaled).
// Takes ownership of waitSyncFileFD (>= 0) on both success and error.
func (vk *headlessVK) renderClear(g *gpuImage, r, gr, b, a float32, waitSyncFileFD int) (int, error) {
	closeWait := func() {
		if waitSyncFileFD >= 0 {
			_ = unix.Close(waitSyncFileFD)
			waitSyncFileFD = -1
		}
	}
	defer closeWait()

	var pin runtime.Pinner
	defer pin.Unpin()

	// Wait for command buffer reuse before recording (simple single-CB demo).
	vkCall(vk.fnDeviceWaitIdle, vk.dev)
	vkCall(vk.fnResetCommandBuffer, vk.cmdBuf, 0)

	cbi := vkCommandBufferBeginInfo{
		sType: vkStructureTypeCommandBufferBeginInfo,
		flags: vkCommandBufferUsageOneTimeSubmit,
	}
	if res := vkCall(vk.fnBeginCommandBuffer, vk.cmdBuf, pinPtr(&pin, &cbi)); res != vkSuccess {
		return -1, fmt.Errorf("vkBeginCommandBuffer: %d", res)
	}

	subRange := vkImageSubresourceRange{
		aspectMask: vkImageAspectColorBit,
		levelCount: 1,
		layerCount: 1,
	}
	toTransfer := vkImageMemoryBarrier{
		sType:               vkStructureTypeImageMemoryBarrier,
		dstAccessMask:       vkAccessTransferWriteBit,
		oldLayout:           vkImageLayoutUndefined,
		newLayout:           vkImageLayoutTransferDstOptimal,
		srcQueueFamilyIndex: vkQueueFamilyIgnored,
		dstQueueFamilyIndex: vkQueueFamilyIgnored,
		image:               g.image,
		subresourceRange:    subRange,
	}
	vkCall(vk.fnCmdPipelineBarrier, vk.cmdBuf,
		vkPipelineStageTopOfPipeBit, vkPipelineStageTransferBit, 0,
		0, 0, 0, 0, 1, pinPtr(&pin, &toTransfer),
	)

	clearColor := [4]float32{r, gr, b, a}
	vkCall(vk.fnCmdClearColorImage, vk.cmdBuf, uintptr(g.image), vkImageLayoutTransferDstOptimal,
		pinPtr(&pin, &clearColor), 1, pinPtr(&pin, &subRange),
	)

	toPresent := vkImageMemoryBarrier{
		sType:               vkStructureTypeImageMemoryBarrier,
		srcAccessMask:       vkAccessTransferWriteBit,
		dstAccessMask:       vkAccessMemoryReadBit,
		oldLayout:           vkImageLayoutTransferDstOptimal,
		newLayout:           vkImageLayoutGeneral,
		srcQueueFamilyIndex: vkQueueFamilyIgnored,
		dstQueueFamilyIndex: vkQueueFamilyIgnored,
		image:               g.image,
		subresourceRange:    subRange,
	}
	vkCall(vk.fnCmdPipelineBarrier, vk.cmdBuf,
		vkPipelineStageTransferBit, vkPipelineStageBottomOfPipeBit, 0,
		0, 0, 0, 0, 1, pinPtr(&pin, &toPresent),
	)

	if res := vkCall(vk.fnEndCommandBuffer, vk.cmdBuf); res != vkSuccess {
		return -1, fmt.Errorf("vkEndCommandBuffer: %d", res)
	}

	pin.Pin(&vk.cmdBuf)
	pin.Pin(&vk.signalSem)
	submit := vkSubmitInfo{
		sType:                vkStructureTypeSubmitInfo,
		commandBufferCount:   1,
		pCommandBuffers:      &vk.cmdBuf,
		signalSemaphoreCount: 1,
		pSignalSemaphores:    &vk.signalSem,
	}
	waitStage := uint32(vkPipelineStageTransferBit)
	if waitSyncFileFD >= 0 {
		imp := vkImportSemaphoreFdInfoKHR{
			sType:      vkStructureTypeImportSemaphoreFdInfoKHR,
			semaphore:  vk.waitSem,
			flags:      vkSemaphoreImportTemporaryBit,
			handleType: vkExternalSemaphoreHandleTypeSyncFD,
			fd:         int32(waitSyncFileFD),
		}
		if res := vkCall(vk.fnImportSemaphoreFdKHR, vk.dev, pinPtr(&pin, &imp)); res != vkSuccess {
			return -1, fmt.Errorf("vkImportSemaphoreFdKHR: %d", res)
		}
		// Ownership of waitSyncFileFD transferred to Vulkan on success.
		waitSyncFileFD = -1
		pin.Pin(&vk.waitSem)
		pin.Pin(&waitStage)
		submit.waitSemaphoreCount = 1
		submit.pWaitSemaphores = &vk.waitSem
		submit.pWaitDstStageMask = &waitStage
	}

	if res := vkCall(vk.fnQueueSubmit, vk.queue, 1, pinPtr(&pin, &submit), 0); res != vkSuccess {
		return -1, fmt.Errorf("vkQueueSubmit: %d", res)
	}

	getSem := vkSemaphoreGetFdInfoKHR{
		sType:      vkStructureTypeSemaphoreGetFdInfoKHR,
		semaphore:  vk.signalSem,
		handleType: vkExternalSemaphoreHandleTypeSyncFD,
	}
	var outFD int32 = -1
	if res := vkCall(vk.fnGetSemaphoreFdKHR, vk.dev, pinPtr(&pin, &getSem), pinPtr(&pin, &outFD)); res != vkSuccess {
		return -1, fmt.Errorf("vkGetSemaphoreFdKHR: %d", res)
	}
	return int(outFD), nil
}

func (vk *headlessVK) Close() {
	if vk == nil {
		return
	}
	if vk.dev != 0 {
		vkCall(vk.fnDeviceWaitIdle, vk.dev)
		if vk.waitSem != 0 {
			vkCall(vk.fnDestroySemaphore, vk.dev, uintptr(vk.waitSem), 0)
		}
		if vk.signalSem != 0 {
			vkCall(vk.fnDestroySemaphore, vk.dev, uintptr(vk.signalSem), 0)
		}
		if vk.cmdPool != 0 {
			vkCall(vk.fnDestroyCommandPool, vk.dev, uintptr(vk.cmdPool), 0)
		}
		vkCall(vk.fnDestroyDevice, vk.dev, 0)
		vk.dev = 0
	}
	if vk.inst != 0 {
		vkCall(vk.fnDestroyInstance, vk.inst, 0)
		vk.inst = 0
	}
}
