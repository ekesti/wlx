+++
title = "XML Code Generation"
description = "Generate typed Go protocol bindings and InterfaceDesc tables from Wayland XML files with cmd/wlx-gen."
+++

# XML Code Generation (`cmd/wlx-gen`)

`cmd/wlx-gen` parses standard Wayland XML protocol definitions using Go's `encoding/xml` and emits typed Go wrappers, listener structs, enums, and shared `wlx.InterfaceDesc` tables that work identically on both `wire` and `sys`.

Generated `wl_message` signatures are tested against upstream `wayland-scanner` C output in [`proto/scanner_oracle_test.go`](https://github.com/ekesti/wlx/blob/main/proto/scanner_oracle_test.go).

## Install and run

```sh
go install ekesti.dev/wlx/cmd/wlx-gen@latest

wlx-gen \
  -xml path/to/my-protocol.xml \
  -pkg myproto \
  -out myproto_gen.go \
  -strip zmy_,my_ \
  -dep ekesti.dev/wlx/proto/core:wl_:/usr/share/wayland/wayland.xml
```

## Example: XML input -> generated Go usage

::code-group

```xml [my-protocol.xml]
<protocol name="my_ext_v1">
  <interface name="zmy_manager_v1" version="2">
    <request name="destroy" type="destructor"/>
    <request name="create_session">
      <arg name="id" type="new_id" interface="zmy_session_v1"/>
      <arg name="surface" type="object" interface="wl_surface"/>
    </request>
  </interface>

  <interface name="zmy_session_v1" version="2">
    <request name="destroy" type="destructor"/>
    <event name="ready">
      <arg name="token" type="string"/>
    </event>
  </interface>
</protocol>
```

```go [Go usage of generated package]
mgrObj, err := reg.Bind(name, &myproto.ManagerV1Interface, min(ver, conn.MaxVersion(&myproto.ManagerV1Interface)))
if err != nil {
	log.Fatal(err)
}
mgr := myproto.ManagerV1FromObject(mgrObj)
defer mgr.Destroy()

session, err := mgr.CreateSession(surf)
if err != nil {
	log.Fatal(err)
}
defer session.Destroy()

session.SetListener(myproto.SessionV1Listener{
	Ready: func(token string) {
		fmt.Println("session ready:", token)
	},
})
```

::

## What `wlx-gen` handles automatically

- Exact Wayland `wl_message` signatures (`?` nullable prefixes, numeric `since` prefixes like `"2u"`, typed vs untyped `new_id`, destructor flags, and FD counts).
- Cross-interface enum references (such as `enum="wl_shm.format"`) and `bitfield="true"` bitmasks.
- Go reserved keyword and method-name escaping (`Type`, `Interface`, `Map`, `Range`, `Default`, `Select`, `Error`, `String`).
- `since` version metadata so callers can guard optional requests against `obj.Version()` and `conn.MaxVersion(...)`.
