export function createResampler(fromRate: number, toRate: number) {
  if (
    !Number.isFinite(fromRate) ||
    !Number.isFinite(toRate) ||
    fromRate <= 0 ||
    toRate <= 0
  )
    throw new Error("Invalid audio sample rate.");
  const step = fromRate / toRate;
  let position = 0;
  let previous = 0;
  return (input: Float32Array) => {
    const output: number[] = [];
    const length = input.length + 1;
    const sample = (index: number) =>
      index === 0 ? previous : input[index - 1];
    while (position + 1 < length) {
      const index = Math.floor(position);
      const fraction = position - index;
      output.push(
        sample(index) + (sample(index + 1) - sample(index)) * fraction,
      );
      position += step;
    }
    position -= length - 1;
    if (input.length) previous = input[input.length - 1];
    return output;
  };
}
export function floatToPCM16(samples: ArrayLike<number>) {
  const pcm = new Int16Array(samples.length);
  for (let index = 0; index < samples.length; index++) {
    const value = Math.max(-1, Math.min(1, samples[index]));
    pcm[index] = value < 0 ? value * 0x8000 : value * 0x7fff;
  }
  return pcm;
}
export function pcmChannels(buffer: ArrayBuffer, channels: number) {
  if (!Number.isInteger(channels) || channels <= 0 || channels > 8)
    throw new Error("Invalid audio channel count.");
  const bytes = buffer.byteLength - (buffer.byteLength % (2 * channels));
  const pcm = new Int16Array(buffer, 0, bytes / 2);
  const frames = pcm.length / channels;
  return Array.from({ length: channels }, (_, channel) =>
    Float32Array.from(
      { length: frames },
      (_, index) => pcm[index * channels + channel] / 0x8000,
    ),
  );
}
