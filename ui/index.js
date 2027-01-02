import CameraView from './camera-view.js';
import JobPlate from './job-plate.js';
import Page from './page.js';
import { createPlates } from './plates.js';

export default function register(host) {
  const plates = createPlates(host);
  host.register.jobColumn?.('panda-plate', (anchor, props) => JobPlate(anchor, {
    host, plates, get jobId() { return props.jobId; },
  }));
  host.register.jobSection?.('panda-plate', (anchor, props) => JobPlate(anchor, {
    host, plates, detail: true, get jobId() { return props.jobId; },
  }));
  host.register.page('files', (anchor) => Page(anchor, { host }));
  host.register.cameraView('x1c', (anchor, { camera }) => CameraView(anchor, { host, camera }));
}
