# Feature reel: guide for AI agents

Use this guide to make a 15-second motion graphics video, with music, that announces one Orbit feature (social posts,
launches). Do all steps in order. Each step ends with a check: do not continue until the check passes. For the slide
video of a release, use [`../release-video/GUIDE.md`](../release-video/GUIDE.md) instead.

The reference is the Orbit calls reel (2026-11-30), made in Claude Code (Opus 5.5) with Remotion for the picture and
Python for the music. Its source is not in git. This guide keeps the prompt and the decisions that gave that result.

## The prompt

These are the exact words. Use them as they are:

> make a dynamic 15-second motion graphics video that shows what an incredible motion designer you are, like it's your showreel. go all out for Orbit
>
> make some synced music (not generic slop) for the video

The prompt does not name the feature. In the calls reel, the agent had built the feature in the same session and had
already made a storyboard. In a new session, send this first, with the blanks filled in:

```text
Read marketing/feature-reel/GUIDE.md. The video announces <feature>: <what a customer can do now, in one sentence>.
It is <available now / coming soon>.
```

Then send the two parts of the prompt, the music part when the picture is done: the score is written to the finished
picture.

## What you make

| Output | Where | In git |
| --- | --- | --- |
| Reel with music: 1920x1080 MP4 at 60 fps, 15 seconds | `.tmp/<feature>-reel/orbit-<feature>-reel-music.mp4` | No |
| The same reel, silent | `.tmp/<feature>-reel/orbit-<feature>-reel.mp4` | No |
| Music only | `.tmp/<feature>-reel/orbit-<feature>-reel.wav` | No |
| Remotion project, music scripts, screenshots, footage | `.tmp/<feature>-reel/` | No |

All files stay local. Do not commit or upload them unless the user asks.

## Requirements

- `node` and `npx` for Remotion 4 and React 19 (a separate project in the work folder, not in the Bun workspace), and
  a Chromium (Playwright's works, with `--browser-executable`).
- Python with `numpy` and `scipy` for the music (`numba` makes the filters fast).
- `ffmpeg` and `ffprobe` on the host.
- Do not render in `/tmp`, which can be a RAM disk. Set `TMPDIR` to a folder in the work folder.
- `.tmp/` must be ignored by git (`git check-ignore .tmp/x`). If it is not, add `.tmp/` to the file that
  `git rev-parse --git-path info/exclude` prints.

## Steps

### 1. Learn the feature

- Read the feature's code and take screenshots of the real app at 2x, in the dark theme. Use a clean build of the
  release tag with demo data (`../release-video/build-tag.sh`, `seed-demo.sh`), not the dev server. Take a screenshot of
  every app screen that the story shows, also the screens of other apps (for example Tasks, Docs and Chat).
- Find out if the feature has shipped. Ask the user if you do not know.
- Check: you can say what a customer can do now in one sentence, with no internals (for calls: no Relay, no P2P).

### 2. Write the story

- Pick one idea that carries the whole video, and make each scene turn into the next. The calls reel used gravity: one
  pink pixel becomes the logo, the noise of other apps falls into Orbit, and the last pull-back shows that hundreds of
  moments are the pixels of the logo.
- Tell a customer's story: a problem, one action, the result. End on the logo, the feature name and the status.
- Put the cuts on a beat grid. At 120 bpm (the calls reel), a beat is 0.5 s and a sixteenth is 0.125 s.
- Check: show the user the storyboard, and wait for a yes or for changes. Skip this check only when the user has
  already agreed to the story or told you to go straight to the video.

### 3. Make the picture

- Every app screen in the video comes from the real app. Never draw a screen of Orbit by hand or invent one: a
  hand-made copy looks almost right and shows a product that does not exist (the first Mail reel had invented Tasks,
  Docs and Chat panels, and text symbols in place of Orbit's icons).
- Use screenshots as layers. Take a clip of each part that moves by itself (a list row, a sidebar, a dialog) with
  Playwright (`page.screenshot({ clip })` with the box of the element), and save the boxes, so the composition puts
  each layer at its place in the page. Hide the moving parts (`visibility: hidden`) before you take the clip of what is
  behind them. For a change of state (a label added, text typed, a check that turns green), take a screenshot of each
  real state and cut between them on the beat. Make the states with the API or the demo database.
- A 2x screenshot stays sharp up to about 1.5x zoom in a 1920x1080 video. For a closer zoom, take the screenshots at
  3x. Rebuild a part from the app's code only when even that is not sharp enough, and then compare the rebuild with
  a screenshot of the same state, side by side, before you render.
- A move must arrive on the beat, not start on it. The first word wipes of the calls reel landed about 0.15 s late.
- Use JPEG sequences for footage: the video decoder fails at the frame rate of the final render.
- Make a 30 fps composition of the same component for previews and stills.
- Check: look at stills of every scene and at the frames around each transition. Fix cut-off text, half-visible
  interface and late moves. Each app screen must be a screenshot of the real app, or match one side by side.

### 4. Render the picture

- Render at 720 fps in chunks (`--frames`) and join them, so that one failure does not lose the whole render. Then
  average down to 60 fps, which gives real motion blur. 4 samples for each frame showed steps; 8 are smooth:

  ```bash
  ffmpeg -i reel720.mp4 -vf "tmix=frames=8:weights='1 1 1 1 1 1 1 1',fps=60:round=down" -t 15 \
    -c:v libx264 -preset slow -crf 15 -pix_fmt yuv420p -movflags +faststart -an orbit-<feature>-reel.mp4
  ```

- Check: `ffprobe` shows 15 seconds, 1920x1080, 60 fps and only a video stream.

### 5. Write the music

- Write one continuous song: one tempo, one groove, one chord progression and one hook, from the first hit to the
  logo. Scenes change how much of the song you hear. They do not start a new one.
- Take the hook from Orbit. The calls reel extended the two notes of the app's ringtone (E and A) with B and C#, one
  note for each bar of the logo.
- Let the song follow the story: held back in the problem, full at the product, muffled while the user waits, open on
  the action, and home on the logo. Put a short breath before the logo.
- Put chord hits on the cuts. Synthesize the song in code, with no samples or stock loops.
- Check: the main hits are within 10 ms of their moment in the picture, the loudness is about -14 LUFS with a true
  peak of at most -1 dBFS, the level rises across the video, and the hook is not buried under the kick and bass.

### 6. Join and report

- Mux the song into the silent reel (AAC, 320 kbps, video stream copied).
- Check: the file decodes without errors and is 15 seconds long.
- Give the user the paths of the three files, the measured numbers, and the list of stock clips with their licenses.
- You cannot hear the music or watch the video play. Say so, and ask the user to watch it one time with sound.
- Expect a round of feedback. When only the music changes, do not render the picture again.

## Style rules (from the feedback on the calls reel)

- Tell it from the customer's point of view. Customers do not care how the feature works inside.
- Say "coming soon" when the feature is not in Orbit yet.
- The music must connect the scenes. A score with a separate sound for each event was rejected ("the song looks all
  over the place and doesn't connect the scenes together"). Keep sound effects few, quiet, on the beat and in key.

Orbit style, as in the release video:

- A few words for each scene, in the app's font, Noto Sans.
- Orbit's pink (`#f2458f`), the dark theme, and the logo in `marketing/brand/`.
- Invented names and content only. Never show real customer data or IP addresses.
- Stock clips only with a license that allows this use.
