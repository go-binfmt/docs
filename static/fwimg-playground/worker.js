// fwimg playground worker: the conversion runs here, off the page's thread,
// so a large input cannot freeze the tab and the Cancel button can end it
// (the page terminates this worker).
//
// Every file is same-origin and loaded by this worker only: engine.js BEFORE
// wasm_exec.js (see the head of engine.js), then fwimg.wasm. No request carries
// the user's file; the bytes arrive by postMessage and leave the same way.
"use strict";

importScripts("engine.js", "wasm_exec.js");

// Not called `module`: engine.js looks for a CommonJS `module`, and a top-level
// `let module` of this script is a binding it must not trip over (the first
// version of this file did, and the engine never loaded in a browser).
let wasmModule = null;

// bufferOf copies the output out of the engine's memory into a transferable
// buffer of its own.
function bufferOf(u8) {
  return u8.buffer.slice(u8.byteOffset, u8.byteOffset + u8.byteLength);
}

self.onmessage = async (e) => {
  const m = e.data;
  try {
    if (m.type === "init") {
      const r = await fetch("fwimg.wasm");
      if (!r.ok) throw new Error("fwimg.wasm: HTTP " + r.status);
      // Compiled once per worker, while it downloads when the server says
      // application/wasm; every conversion then starts a new instance of it.
      try {
        wasmModule = await WebAssembly.compileStreaming(r.clone());
      } catch (_) {
        wasmModule = await self.FwimgEngine.compile(await r.arrayBuffer());
      }
      self.postMessage({ type: "ready", limits: self.FwimgEngine.limits });
    } else if (m.type === "convert") {
      if (!wasmModule) throw new Error("the engine is not loaded");
      // The output goes to the page as soon as the conversion is done: the
      // two `fwimg info` runs that follow hash the whole image and take longer.
      const early = (o) => {
        const transfer = [];
        if (o.output) {
          o.output = bufferOf(o.output);
          transfer.push(o.output);
        }
        self.postMessage({ type: "output", id: m.id, result: o }, transfer);
      };
      const res = await self.FwimgEngine.convert(wasmModule, new Uint8Array(m.input), m.options, m.name, early);
      res.output = null; // already delivered
      self.postMessage({ type: "done", id: m.id, result: res });
    }
  } catch (err) {
    self.postMessage({ type: "error", id: m.id, message: String(err && err.message ? err.message : err) });
  }
};
