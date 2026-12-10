import { ref, onBeforeUnmount } from "vue";
import { auth } from "../stores/auth";

// A sound path is playable when it is a real file: not empty and not a stream
// URL such as local_stream://moh.
export function playableSound(path: unknown): path is string {
  return typeof path === "string" && path !== "" && !path.includes("://");
}

// useSoundQueue plays library sounds one after another, the way a call hears a
// flow's prompts in order. The audio endpoint needs the console JWT, which a
// plain <audio src> can't send, so each file is fetched as a blob first (as
// AudioPicker's preview does). play() replaces whatever is queued or playing.
export function useSoundQueue() {
  // The path being played now ("" when idle), for a "playing" marker.
  const current = ref("");
  const error = ref("");
  let el: HTMLAudioElement | null = null;
  let blobUrl = "";
  // Bumped by every play/stop so a fetch that resolves late plays nothing.
  let gen = 0;

  function release() {
    if (el) {
      el.onended = el.onerror = null;
      el.pause();
      el = null;
    }
    if (blobUrl) {
      URL.revokeObjectURL(blobUrl);
      blobUrl = "";
    }
  }

  function stop() {
    gen++;
    release();
    current.value = "";
  }

  async function play(paths: string[]) {
    stop();
    error.value = "";
    const mine = gen;
    for (const path of paths) {
      current.value = path;
      try {
        const token = auth.token();
        const res = await fetch(`/v1/audio/preview?path=${encodeURIComponent(path)}`, {
          headers: token ? { Authorization: `Bearer ${token}` } : {},
        });
        if (mine !== gen) return;
        if (!res.ok) throw new Error();
        const blob = await res.blob();
        if (mine !== gen) return;
        blobUrl = URL.createObjectURL(blob);
        const audio = new Audio(blobUrl);
        el = audio;
        await new Promise<void>((resolve, reject) => {
          audio.onended = () => resolve();
          audio.onerror = () => reject(new Error());
          audio.play().catch(reject);
        });
      } catch {
        if (mine !== gen) return;
        // One unplayable file doesn't silence the rest of the prompts.
        error.value = "couldn't play " + path.split("/").pop();
      }
      if (mine !== gen) return;
      release();
    }
    current.value = "";
  }

  onBeforeUnmount(stop);
  return { current, error, play, stop };
}
