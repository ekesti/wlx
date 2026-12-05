package proto_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/ekesti/wlx"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/proto/wlr"
	"github.com/ekesti/wlx/proto/wp"
	"github.com/ekesti/wlx/proto/xdg"
	"github.com/ekesti/wlx/proto/zwp"
)

type scannedMsg struct {
	name string
	sig  string
}

var (
	reMsgArray = regexp.MustCompile(`(?s)static const struct wl_message (\w+)_(requests|events)\[\] = \{(.*?)\};`)
	reMsgEntry = regexp.MustCompile(`\{\s*"([^"]+)",\s*"([^"]*)",`)
)

func parseScannerPrivateCode(t *testing.T, xmlPath string) map[string]struct {
	requests []scannedMsg
	events   []scannedMsg
} {
	t.Helper()
	cmd := exec.Command("wayland-scanner", "private-code", xmlPath, "/dev/stdout")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("wayland-scanner %s failed: %v\n%s", xmlPath, err, out)
	}
	res := make(map[string]struct {
		requests []scannedMsg
		events   []scannedMsg
	})
	for _, m := range reMsgArray.FindAllStringSubmatch(string(out), -1) {
		iface, kind, body := m[1], m[2], m[3]
		var msgs []scannedMsg
		for _, e := range reMsgEntry.FindAllStringSubmatch(body, -1) {
			msgs = append(msgs, scannedMsg{name: e[1], sig: e[2]})
		}
		entry := res[iface]
		if kind == "requests" {
			entry.requests = msgs
		} else {
			entry.events = msgs
		}
		res[iface] = entry
	}
	return res
}

func TestSignaturesMatchWaylandScanner(t *testing.T) {
	if _, err := exec.LookPath("wayland-scanner"); err != nil {
		t.Skip("wayland-scanner not in PATH")
	}
	wlXML := os.Getenv("WAYLAND_XML")
	protoDir := os.Getenv("WAYLAND_PROTOCOLS_DIR")
	if wlXML == "" || protoDir == "" {
		t.Skip("WAYLAND_XML or WAYLAND_PROTOCOLS_DIR unset")
	}

	cases := []struct {
		xmlPath string
		ifaces  []*wlx.InterfaceDesc
	}{
		{
			xmlPath: wlXML,
			ifaces: []*wlx.InterfaceDesc{
				&core.DisplayInterface,
				&core.RegistryInterface,
				&core.CallbackInterface,
				&core.CompositorInterface,
				&core.ShmPoolInterface,
				&core.ShmInterface,
				&core.BufferInterface,
				&core.DataOfferInterface,
				&core.DataSourceInterface,
				&core.DataDeviceInterface,
				&core.DataDeviceManagerInterface,
				&core.SurfaceInterface,
				&core.SeatInterface,
				&core.PointerInterface,
				&core.KeyboardInterface,
				&core.TouchInterface,
				&core.OutputInterface,
				&core.RegionInterface,
				&core.SubcompositorInterface,
				&core.SubsurfaceInterface,
			},
		},
		{
			xmlPath: filepath.Join(protoDir, "stable/xdg-shell/xdg-shell.xml"),
			ifaces: []*wlx.InterfaceDesc{
				&xdg.WmBaseInterface,
				&xdg.PositionerInterface,
				&xdg.SurfaceInterface,
				&xdg.ToplevelInterface,
				&xdg.PopupInterface,
			},
		},
		{
			xmlPath: filepath.Join(protoDir, "staging/xdg-activation/xdg-activation-v1.xml"),
			ifaces: []*wlx.InterfaceDesc{
				&xdg.ActivationV1Interface,
				&xdg.ActivationTokenV1Interface,
			},
		},
		{
			xmlPath: filepath.Join(protoDir, "unstable/xdg-decoration/xdg-decoration-unstable-v1.xml"),
			ifaces: []*wlx.InterfaceDesc{
				&xdg.DecorationManagerV1Interface,
				&xdg.ToplevelDecorationV1Interface,
			},
		},
		{
			xmlPath: filepath.Join(protoDir, "unstable/xdg-foreign/xdg-foreign-unstable-v2.xml"),
			ifaces: []*wlx.InterfaceDesc{
				&xdg.ExporterV2Interface,
				&xdg.ImporterV2Interface,
				&xdg.ExportedV2Interface,
				&xdg.ImportedV2Interface,
			},
		},
		{
			xmlPath: filepath.Join(protoDir, "unstable/xdg-output/xdg-output-unstable-v1.xml"),
			ifaces: []*wlx.InterfaceDesc{
				&xdg.OutputManagerV1Interface,
				&xdg.OutputV1Interface,
			},
		},
		{
			xmlPath: filepath.Join(protoDir, "stable/linux-dmabuf/linux-dmabuf-v1.xml"),
			ifaces: []*wlx.InterfaceDesc{
				&wp.LinuxDmabufV1Interface,
				&wp.LinuxBufferParamsV1Interface,
				&wp.LinuxDmabufFeedbackV1Interface,
			},
		},
		{
			xmlPath: filepath.Join(protoDir, "staging/linux-drm-syncobj/linux-drm-syncobj-v1.xml"),
			ifaces: []*wlx.InterfaceDesc{
				&wp.LinuxDrmSyncobjManagerV1Interface,
				&wp.LinuxDrmSyncobjTimelineV1Interface,
				&wp.LinuxDrmSyncobjSurfaceV1Interface,
			},
		},
		{
			xmlPath: filepath.Join(protoDir, "stable/presentation-time/presentation-time.xml"),
			ifaces: []*wlx.InterfaceDesc{
				&wp.PresentationInterface,
				&wp.PresentationFeedbackInterface,
			},
		},
		{
			xmlPath: filepath.Join(protoDir, "staging/ext-data-control/ext-data-control-v1.xml"),
			ifaces: []*wlx.InterfaceDesc{
				&wp.DataControlManagerV1Interface,
				&wp.DataControlDeviceV1Interface,
				&wp.DataControlSourceV1Interface,
				&wp.DataControlOfferV1Interface,
			},
		},
		{
			xmlPath: filepath.Join(protoDir, "stable/viewporter/viewporter.xml"),
			ifaces: []*wlx.InterfaceDesc{
				&wp.ViewporterInterface,
				&wp.ViewportInterface,
			},
		},
		{
			xmlPath: filepath.Join(protoDir, "staging/fractional-scale/fractional-scale-v1.xml"),
			ifaces: []*wlx.InterfaceDesc{
				&wp.FractionalScaleManagerV1Interface,
				&wp.FractionalScaleV1Interface,
			},
		},
		{
			xmlPath: filepath.Join(protoDir, "staging/cursor-shape/cursor-shape-v1.xml"),
			ifaces: []*wlx.InterfaceDesc{
				&wp.CursorShapeManagerV1Interface,
				&wp.CursorShapeDeviceV1Interface,
			},
		},
		{
			xmlPath: filepath.Join(protoDir, "unstable/text-input/text-input-unstable-v3.xml"),
			ifaces: []*wlx.InterfaceDesc{
				&zwp.TextInputManagerV3Interface,
				&zwp.TextInputV3Interface,
			},
		},
	}

	if wlrDir := os.Getenv("WLR_PROTOCOLS_DIR"); wlrDir != "" {
		cases = append(cases,
			struct {
				xmlPath string
				ifaces  []*wlx.InterfaceDesc
			}{
				xmlPath: filepath.Join(wlrDir, "unstable/wlr-layer-shell-unstable-v1.xml"),
				ifaces: []*wlx.InterfaceDesc{
					&wlr.LayerShellV1Interface,
					&wlr.LayerSurfaceV1Interface,
				},
			},
			struct {
				xmlPath string
				ifaces  []*wlx.InterfaceDesc
			}{
				xmlPath: filepath.Join(wlrDir, "unstable/wlr-data-control-unstable-v1.xml"),
				ifaces: []*wlx.InterfaceDesc{
					&wlr.DataControlManagerV1Interface,
					&wlr.DataControlDeviceV1Interface,
					&wlr.DataControlSourceV1Interface,
					&wlr.DataControlOfferV1Interface,
				},
			},
		)
	}

	for _, tc := range cases {
		scanned := parseScannerPrivateCode(t, tc.xmlPath)
		for _, desc := range tc.ifaces {
			want := scanned[desc.Name]
			compareMsgs(t, desc.Name, "request", desc.Requests, want.requests)
			compareMsgs(t, desc.Name, "event", desc.Events, want.events)
		}
	}
}

func compareMsgs(t *testing.T, iface, kind string, got []wlx.MsgDesc, want []scannedMsg) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s %ss count: got %d, want %d", iface, kind, len(got), len(want))
	}
	for i := range got {
		if got[i].Name != want[i].name {
			t.Errorf("%s %s[%d] name: got %q, want %q", iface, kind, i, got[i].Name, want[i].name)
		}
		if got[i].Signature != want[i].sig {
			t.Errorf("%s.%s %s signature: got %q, want %q", iface, got[i].Name, kind, got[i].Signature, want[i].sig)
		}
		sigArgs := wlx.SigArgCount(want[i].sig)
		if len(got[i].Types) != sigArgs {
			t.Errorf("%s.%s %s Types len=%d want %d (sig=%q)",
				iface, got[i].Name, kind, len(got[i].Types), sigArgs, want[i].sig)
		}
	}
}
