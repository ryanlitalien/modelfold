// 3D preview: an interactive viewer, plus one-off renders for file thumbnails.
// Loaded on demand by index.html. Everything it imports is served by Modelfold itself.
import * as THREE from "three";
import { OrbitControls } from "three/addons/controls/OrbitControls.js";
import { STLLoader } from "three/addons/loaders/STLLoader.js";
import { ThreeMFLoader } from "three/addons/loaders/3MFLoader.js";
import { OBJLoader } from "three/addons/loaders/OBJLoader.js";
import { unzipSync } from "three/addons/libs/fflate.module.js";

const OCCT = "/vendor/occt-import-js-0.0.23/";
const COLOR = 0x7aa7d9;
const material = () => new THREE.MeshStandardMaterial({ color: COLOR, roughness: 0.65, metalness: 0.05, side: THREE.DoubleSide });

// STEP is converted to triangles in a worker, which is discarded afterwards to free its memory.
function parseStep(buf, signal) {
  return new Promise((resolve, reject) => {
    const w = new Worker(OCCT + "occt-import-js-worker.js");
    const stop = () => { w.terminate(); signal?.removeEventListener("abort", abort); };
    const abort = () => { stop(); reject(new DOMException("Aborted", "AbortError")); };
    signal?.addEventListener("abort", abort);
    w.onerror = e => { stop(); reject(new Error(e.message || "STEP reader failed")); };
    w.onmessage = e => {
      stop();
      if (!e.data?.success) return reject(new Error("could not read this STEP file"));
      const g = new THREE.Group();
      for (const m of e.data.meshes) {
        const geo = new THREE.BufferGeometry();
        geo.setAttribute("position", new THREE.Float32BufferAttribute(m.attributes.position.array, 3));
        if (m.attributes.normal) geo.setAttribute("normal", new THREE.Float32BufferAttribute(m.attributes.normal.array, 3));
        geo.setIndex(new THREE.BufferAttribute(Uint32Array.from(m.index.array), 1));
        if (!m.attributes.normal) geo.computeVertexNormals();
        const mat = material();
        if (m.color) mat.color.setRGB(m.color[0], m.color[1], m.color[2]); // already linear
        g.add(new THREE.Mesh(geo, mat));
      }
      resolve(g);
    };
    w.postMessage({ format: "step", buffer: new Uint8Array(buf), params: null });
  });
}

// parse returns { object, info: { size: [x, y, z], triangles } }. Printing files are Z-up.
export async function parse(buf, ext, signal) {
  let object;
  if (ext === ".stl") {
    object = new THREE.Mesh(new STLLoader().parse(buf), material());
  } else if (ext === ".3mf") {
    object = new ThreeMFLoader().parse(buf);
  } else if (ext === ".obj") {
    object = new OBJLoader().parse(new TextDecoder().decode(buf));
    object.traverse(o => { if (o.isMesh) o.material = material(); });
  } else if (ext === ".step" || ext === ".stp") {
    object = await parseStep(buf, signal);
  } else {
    throw new Error("no 3D preview for " + ext);
  }
  let triangles = 0;
  object.traverse(o => {
    if (!o.isMesh) return;
    const g = o.geometry;
    if (!g.attributes.normal) g.computeVertexNormals();
    triangles += (g.index ? g.index.count : g.attributes.position.count) / 3;
  });
  const box = new THREE.Box3().setFromObject(object);
  if (!triangles || box.isEmpty()) { dispose(object); throw new Error("no geometry found in this file"); }
  return { object, info: { size: box.getSize(new THREE.Vector3()).toArray(), triangles: Math.round(triangles) } };
}

// Slicers often store a rendered plate picture inside the 3MF. Only that entry is unpacked.
export function embedded3MFImage(buf) {
  const rank = n => /^Metadata\/plate_1\.png$/i.test(n) ? 0 : /^Metadata\/(plate_\d+|thumbnail)\.png$/i.test(n) ? 1 : /thumbnail[^/]*\.png$/i.test(n) ? 2 : 9;
  let files;
  try { files = unzipSync(new Uint8Array(buf), { filter: f => rank(f.name) < 9 && f.originalSize < 2e7 }); } catch { return null; }
  const best = Object.keys(files).filter(n => files[n].length > 200).sort((a, b) => rank(a) - rank(b))[0];
  return best ? new Blob([files[best]], { type: "image/png" }) : null;
}

// meshBytes is how much geometry there is to parse. A 3MF is a zip, so its own size says little.
export function meshBytes(buf, ext) {
  if (ext !== ".3mf") return buf.byteLength;
  let n = 0;
  try { unzipSync(new Uint8Array(buf), { filter: f => { if (/\.model$/i.test(f.name)) n += f.originalSize; return false; } }); } catch { return 0; }
  return n;
}

export function dispose(object) {
  object.traverse(o => {
    o.geometry?.dispose();
    for (const m of [].concat(o.material || [])) m.dispose();
  });
}

function buildScene(object) {
  const scene = new THREE.Scene();
  scene.background = new THREE.Color(0x0a0d12);
  scene.add(new THREE.HemisphereLight(0xffffff, 0x444a55, 1.6));
  scene.add(object);
  const box = new THREE.Box3().setFromObject(object);
  const center = box.getCenter(new THREE.Vector3());
  const radius = Math.max(box.getSize(new THREE.Vector3()).length() / 2, 1e-3);
  const camera = new THREE.PerspectiveCamera(35, 4 / 3, radius / 100, radius * 100);
  camera.up.set(0, 0, 1);
  // The light travels with the camera, so the side being looked at is always lit.
  const key = new THREE.DirectionalLight(0xffffff, 1.8);
  key.position.set(radius, radius, radius);
  camera.add(key);
  scene.add(camera);
  const place = aspect => {
    camera.aspect = aspect;
    const fit = Math.tan(THREE.MathUtils.degToRad(35 / 2)) * Math.min(1, aspect);
    camera.position.copy(center).add(new THREE.Vector3(0.75, -1, 0.65).setLength(radius / Math.sin(Math.atan(fit)) * 0.95));
    camera.lookAt(center);
    camera.updateProjectionMatrix();
  };
  place(4 / 3);
  return { scene, camera, center, place };
}

let thumbRenderer;
export async function renderThumb(object) {
  if (!thumbRenderer) {
    thumbRenderer = new THREE.WebGLRenderer({ antialias: true, preserveDrawingBuffer: true });
    thumbRenderer.setSize(320, 240, false);
  }
  const { scene, camera } = buildScene(object);
  thumbRenderer.render(scene, camera);
  const blob = await new Promise(r => thumbRenderer.domElement.toBlob(r, "image/webp", 0.85));
  scene.remove(object);
  if (!blob) throw new Error("could not draw a thumbnail");
  return blob;
}

// show puts an interactive view of object inside el and returns { reset, close }.
export function show(el, object) {
  const renderer = new THREE.WebGLRenderer({ antialias: true });
  renderer.setPixelRatio(Math.min(devicePixelRatio, 2));
  const { scene, camera, center, place } = buildScene(object);
  el.replaceChildren(renderer.domElement);
  renderer.domElement.style.cssText = "width:100%;height:100%;display:block;cursor:grab;touch-action:none";
  const controls = new OrbitControls(camera, renderer.domElement);
  controls.target.copy(center);
  const draw = () => renderer.render(scene, camera);
  controls.addEventListener("change", draw);
  const resize = () => {
    const w = el.clientWidth, h = el.clientHeight;
    if (!w || !h) return;
    renderer.setSize(w, h, false);
    camera.aspect = w / h;
    camera.updateProjectionMatrix();
    draw();
  };
  const reset = () => { place((el.clientWidth || 4) / (el.clientHeight || 3)); controls.target.copy(center); controls.update(); draw(); };
  const ro = new ResizeObserver(resize);
  ro.observe(el);
  resize();
  reset();
  return {
    reset,
    close() { ro.disconnect(); controls.dispose(); dispose(object); renderer.dispose(); renderer.forceContextLoss(); renderer.domElement.remove(); }
  };
}
