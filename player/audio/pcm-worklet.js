// The Go mixer owns the clock, resampling and transitions. The port only
// carries stereo buffers. Credit goes back when a whole buffer was heard.
class StereoOutput extends AudioWorkletProcessor {
  constructor() {
    super()
    this.queue = []
    this.offset = 0
    this.alive = true
    this.port.onmessage = ({data}) => {
      if (data === "close" || data === "flush") {
        this.queue.length = this.offset = 0
        if (data === "close") this.alive = false
      } else {
        this.queue.push(data)
      }
    }
  }

  process(_, outputs) {
    const [left, right] = outputs[0]
    if (!left || !right) return this.alive
    // Output buffers are initialized to silence on underrun.
    let at = 0
    while (at < left.length && this.queue.length) {
      const {pcm, generation} = this.queue[0]
      const end = Math.min(left.length, at + (pcm.length - this.offset) / 2)
      for (; at < end; at++) {
        left[at] = pcm[this.offset++]
        right[at] = pcm[this.offset++]
      }
      if (this.offset === pcm.length) {
        this.queue.shift()
        this.offset = 0
        this.port.postMessage(generation)
      }
    }
    return this.alive
  }
}
registerProcessor("amcore-stereo", StereoOutput)
