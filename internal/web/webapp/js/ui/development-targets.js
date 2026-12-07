// Delivery is independent of the language/toolchain and of verification evidence.
const developmentDeliveryCategories = {
  windows: ['delivery_windows', 'Windows application'], darwin: ['delivery_darwin', 'macOS application'],
  linux: ['delivery_linux', 'Linux application'], 'docker-linux': ['delivery_docker_linux', 'Docker · Linux containers'],
  'docker-windows': ['delivery_docker_windows', 'Docker · Windows containers'],
};
export function developmentTarget(value, text) {
  const match = /^(windows|darwin|linux|docker-linux|docker-windows)-(amd64|arm64)$/.exec(String(value));
  if (!match) return {category: String(value), architecture: '', label: String(value)};
  const category = text(...developmentDeliveryCategories[match[1]]), architecture = match[2] === 'amd64' ? 'x64' : 'ARM64';
  return {category, architecture, label: `${category} · ${architecture}`};
}
