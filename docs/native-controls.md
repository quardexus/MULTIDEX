# Native dropdown presentation

The shell and the injected application SDK use the same
[`native-selects.js`](../internal/web/webapp/js/native-selects.js) defaults.
Installed applications receive these defaults when their document loads; their
signed files and package versions are unchanged. The SDK loads the helper through
the frame's existing resource capability URL, including opaque browser frames.

An ordinary, visible, single-line `<select>` keeps its original DOM node,
options, value, keyboard handling, focus, validation and events. The host adds a
12px chevron, inset 10px from the trailing edge, and reserves at least 34px of
trailing padding. Larger authored padding is retained. Background color, border,
font, height and other application styling remain owned by the application.
The chevron follows the control's text color and moves to the left in RTL.
Forced-colors mode uses the browser's native arrow. Temporarily disabling a
control does not change its spacing.

Custom pickers keep their own presentation. The defaults skip `appearance:none`,
authored background images, nearby custom arrow decorations, hidden/transparent/
clipped proxies, `multiple`, and listboxes with `size > 1`. The existing Multidex
custom model/provider/effort pickers are excluded. An application with another
custom implementation can explicitly exclude a select or its containing element:

```html
<select data-mdx-native-select-custom>...</select>
```

The host rechecks affected selects after insertion, visibility/style changes,
stylesheet loads and theme changes, and releases its defaults when a control
becomes custom. Work is coalesced per animation frame. Appending ordinary chat
text does not rescan or remeasure dropdowns. The helper does not enter shadow roots
or independently served nested frames.

The private `data-mdx-native-select` marker and `--_mdx-native-select-*` properties
belong to the host and are not an application styling API.
