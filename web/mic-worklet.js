'use strict';
// Microphone capture for calls from the admin page: turns the input into 16 kHz
// mono signed 16-bit PCM and posts it to the page in 60 ms chunks (960 samples),
// which the page sends to the call. Resamples when the context isn't at 16 kHz.

const RATE = 16000;
const CHUNK = 960;

class MicCapture extends AudioWorkletProcessor {
  constructor() {
    super();
    this.ratio = sampleRate / RATE; // sampleRate: the context's, a global here
    this.t = 0; // where the next output sample falls, in input samples from this block's start
    this.last = 0; // the previous block's last (filtered) sample
    this.lp = 0; // one-pole low-pass state, against aliasing when downsampling
    this.alpha = 1 - Math.exp((-2 * Math.PI * 7000) / sampleRate);
    this.out = new Int16Array(CHUNK);
    this.n = 0;
  }

  push(v) {
    const s = Math.max(-1, Math.min(1, v));
    this.out[this.n++] = s < 0 ? s * 0x8000 : s * 0x7fff;
    if (this.n === CHUNK) {
      this.port.postMessage(this.out.buffer, [this.out.buffer]);
      this.out = new Int16Array(CHUNK);
      this.n = 0;
    }
  }

  process(inputs) {
    const raw = inputs[0] && inputs[0][0];
    if (!raw) return true;
    if (this.ratio === 1) {
      for (let i = 0; i < raw.length; i++) this.push(raw[i]);
      return true;
    }
    const input = new Float32Array(raw.length);
    for (let i = 0; i < raw.length; i++) {
      this.lp += this.alpha * (raw[i] - this.lp);
      input[i] = this.lp;
    }
    let t = this.t;
    for (;;) {
      const i = Math.floor(t);
      if (i + 1 >= input.length) break;
      const a = i < 0 ? this.last : input[i];
      const b = input[i + 1];
      this.push(a + (b - a) * (t - i));
      t += this.ratio;
    }
    this.t = t - input.length;
    this.last = input[input.length - 1];
    return true;
  }
}

registerProcessor('mic-capture', MicCapture);
