import CameraView from './camera-view.js';
import Page from './page.js';

export default function register(host) {
  host.register.page('files', (anchor) => Page(anchor, { host }));
  host.register.cameraView('x1c', (anchor, { camera }) => CameraView(anchor, { host, camera }));
}
