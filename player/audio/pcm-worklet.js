// The Go mixer owns the clock, resampling and transitions. The port only
// carries stereo buffers. Credit goes back when a whole buffer was heard.
class StereoOutput extends AudioWorkletProcessor {
  constructor() {
    super()
    this.queue = []
    this.offset = 0
    this.alive = true
    this.port.onmessage = ({data}) => {
      if (data === "close") {
        this.queue.length = this.offset = 0
        this.alive = false
      } else if (data.fadeFrames !== undefined) {
        this.fadeOut(data.fadeFrames)
      } else {
        this.queue.push(data)
      }
    }
  }

  // Retire the old generation with a short ramp, not an abrupt cut.
  // Trim only its tail: a fast resume can already be behind this message.
  fadeOut(frames) {
    let available = -this.offset
    for (const item of this.queue) available += item.pcm.length
    const count = Math.min(frames, available / 2)
    let kept = 0, pos = 0
    while (pos < count) {
      const item = this.queue[kept]
      const pcm = item.pcm
      let i = kept === 0 ? this.offset : 0
      while (i < pcm.length && pos < count) {
        const gain = (count - 1 - pos++) / Math.max(1, count - 1)
        pcm[i++] *= gain
        pcm[i++] *= gain
      }
      item.pcm = pcm.subarray(0, i)
      kept++
    }
    this.queue.length = kept
    if (!kept) this.offset = 0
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
