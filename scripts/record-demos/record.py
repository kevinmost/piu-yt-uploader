#!/usr/bin/env python3
"""Record repeatable README demo animations for Stream Cab.

Spins up the local Go demohub server (real cloudserver + compiled React UI +
mock Google OAuth + synthetic 720p packed previews & sample MP4 clip), drives
headless Chrome via Playwright across 3 common flows, and encodes crisp,
compact animated WebP files in docs/demos/.
"""

import os
import shutil
import subprocess
import sys
import tempfile
import time
import urllib.request
from pathlib import Path
from playwright.sync_api import Page, sync_playwright

ROOT = Path(__file__).resolve().parents[2]
OUT_DIR = ROOT / "docs" / "demos"
VIEWPORT = {"width": 1100, "height": 820}

CURSOR_INIT_JS = """
(() => {
  const ensureCursor = () => {
    if (!document.body || document.getElementById('__demo_cursor')) return;
    const dot = document.createElement('div');
    dot.id = '__demo_cursor';
    Object.assign(dot.style, {
      position: 'fixed',
      top: '0px',
      left: '0px',
      width: '20px',
      height: '20px',
      marginLeft: '-10px',
      marginTop: '-10px',
      borderRadius: '9999px',
      border: '2.5px solid rgba(129, 140, 248, 0.95)',
      background: 'rgba(99, 102, 241, 0.28)',
      boxShadow: '0 0 12px rgba(99, 102, 241, 0.55)',
      pointerEvents: 'none',
      zIndex: '2147483647',
      transform: 'translate(-100px, -100px)',
      transition: 'width 0.12s ease, height 0.12s ease, margin 0.12s ease, background 0.12s ease',
    });
    document.body.appendChild(dot);

    window.addEventListener('mousemove', (e) => {
      dot.style.transform = `translate(${e.clientX}px, ${e.clientY}px)`;
    }, { passive: true });
    window.addEventListener('mousedown', () => {
      dot.style.width = '14px';
      dot.style.height = '14px';
      dot.style.marginLeft = '-7px';
      dot.style.marginTop = '-7px';
      dot.style.background = 'rgba(129, 140, 248, 0.7)';
    }, { passive: true });
    window.addEventListener('mouseup', () => {
      dot.style.width = '20px';
      dot.style.height = '20px';
      dot.style.marginLeft = '-10px';
      dot.style.marginTop = '-10px';
      dot.style.background = 'rgba(99, 102, 241, 0.28)';
    }, { passive: true });
  };
  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', ensureCursor);
  } else {
    ensureCursor();
  }
})();
"""


def set_demo_user(base_url: str, user: str) -> None:
    with urllib.request.urlopen(f"{base_url}/demo/set-user?user={user}", timeout=5) as resp:
        resp.read()


def smooth_click(page: Page, locator, pause_after: float = 0.5) -> None:
    locator.scroll_into_view_if_needed()
    box = locator.bounding_box()
    if box:
        cx = box["x"] + box["width"] / 2
        cy = box["y"] + box["height"] / 2
        page.mouse.move(cx, cy, steps=16)
        time.sleep(0.15)
        page.mouse.down()
        time.sleep(0.08)
        page.mouse.up()
    else:
        locator.click()
    time.sleep(pause_after)


def encode_webp(webm_path: Path, webp_path: Path, trim_start: float = 0.6) -> None:
    webp_path.parent.mkdir(parents=True, exist_ok=True)
    cmd = [
        "ffmpeg",
        "-y",
        "-hide_banner",
        "-loglevel",
        "error",
        "-ss",
        f"{trim_start:.2f}",
        "-i",
        str(webm_path),
        "-vf",
        "fps=8,scale=840:-2:flags=lanczos",
        "-vcodec",
        "libwebp",
        "-lossless",
        "0",
        "-compression_level",
        "5",
        "-q:v",
        "68",
        "-loop",
        "0",
        "-an",
        str(webp_path),
    ]
    subprocess.run(cmd, check=True)
    size_kb = webp_path.stat().st_size / 1024
    print(f"  encoded {webp_path.relative_to(ROOT)} ({size_kb:.0f} KB)")


def start_demohub(binary_path: Path):
    proc = subprocess.Popen(
        [str(binary_path), "-addr", "127.0.0.1:0"],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    assert proc.stdout is not None
    line = proc.stdout.readline().strip()
    if not line.startswith("READY "):
        err = proc.stderr.read() if proc.stderr else ""
        proc.kill()
        raise RuntimeError(f"demohub failed to start: {line!r}\n{err}")
    base_url = line.split(" ", 1)[1].strip()
    return proc, base_url


def sign_in_context(context, base_url: str, user: str, dest: str) -> Page:
    set_demo_user(base_url, user)
    page = context.new_page()
    page.add_init_script(CURSOR_INIT_JS)
    page.goto(f"{base_url}/auth/google/login?arcade=neon-arcade&scope=signin&return_to={dest}", wait_until="networkidle")
    return page


def record_flow_1_dvr_scrub_extract(browser, binary_path: Path, tmp_dir: Path) -> None:
    print("Recording Flow 1: DVR scrubbing & clip extraction...")
    proc, base_url = start_demohub(binary_path)
    vid_dir = tmp_dir / "flow1"
    vid_dir.mkdir(parents=True, exist_ok=True)
    try:
        # First create an authenticated storage state before recording starts so the clip opens right on the DVR UI.
        auth_ctx = browser.new_context(viewport=VIEWPORT)
        auth_page = sign_in_context(auth_ctx, base_url, "owner", "/a/neon-arcade")
        auth_page.wait_for_selector("text=PIU Phoenix Cab", timeout=10000)
        state_path = tmp_dir / "owner_state.json"
        auth_ctx.storage_state(path=str(state_path))
        auth_ctx.close()

        ctx = browser.new_context(
            viewport=VIEWPORT,
            storage_state=str(state_path),
            record_video_dir=str(vid_dir),
            record_video_size=VIEWPORT,
        )
        page = ctx.new_page()
        page.add_init_script(CURSOR_INIT_JS)
        page.goto(f"{base_url}/a/neon-arcade", wait_until="networkidle")
        page.wait_for_selector("text=Extract Clip", timeout=10000)
        time.sleep(0.9)

        # Hover smoothly across the DVR timeline track to showcase 720p preview scrubbing.
        track = page.locator("div.cursor-crosshair").first
        track.scroll_into_view_if_needed()
        box = track.bounding_box()
        assert box is not None
        mid_y = box["y"] + box["height"] * 0.55
        for frac in [0.18, 0.38, 0.62, 0.84]:
            page.mouse.move(box["x"] + box["width"] * frac, mid_y, steps=18)
            time.sleep(0.55)

        # Click "Last 5m" preset to tighten selection cleanly, then "Auto" zoom.
        last5 = page.get_by_role("button", name="Last 5m")
        if last5.count() > 0:
            smooth_click(page, last5, pause_after=0.55)
        auto_btn = page.get_by_role("button", name="Auto", exact=True)
        if auto_btn.count() > 0:
            smooth_click(page, auto_btn, pause_after=0.7)

        # Enter a clip title and click Extract Clip.
        title_input = page.locator("input[placeholder*='title' i], input[placeholder*='optional' i]").first
        smooth_click(page, title_input, pause_after=0.2)
        title_input.type("Beethoven Virus S18 - Stage Pass", delay=28)
        time.sleep(0.35)

        extract_btn = page.get_by_role("button", name="Extract Clip")
        smooth_click(page, extract_btn, pause_after=0.4)

        # Scroll down to Your Clips and watch live progress finish to Ready.
        clips_heading = page.locator("text=Your Clips").first
        clips_heading.scroll_into_view_if_needed()
        page.wait_for_selector("text=Beethoven Virus S18 - Stage Pass", timeout=10000)
        # Wait for simulated daemon to finish extracting + uploading to Ready (~2.5s).
        time.sleep(3.2)

        video_path = Path(page.video.path())
        ctx.close()
        encode_webp(video_path, OUT_DIR / "dvr-scrub-extract.webp", trim_start=0.5)
    finally:
        proc.terminate()
        proc.wait(timeout=5)


def record_flow_2_clip_upload_archive(browser, binary_path: Path, tmp_dir: Path) -> None:
    print("Recording Flow 2: Clip playback, YouTube upload & archiving...")
    proc, base_url = start_demohub(binary_path)
    vid_dir = tmp_dir / "flow2"
    vid_dir.mkdir(parents=True, exist_ok=True)
    try:
        auth_ctx = browser.new_context(viewport=VIEWPORT)
        auth_page = sign_in_context(auth_ctx, base_url, "owner", "/a/neon-arcade")
        auth_page.wait_for_selector("text=Your Clips", timeout=10000)
        state_path = tmp_dir / "owner_state2.json"
        auth_ctx.storage_state(path=str(state_path))
        auth_ctx.close()

        ctx = browser.new_context(
            viewport=VIEWPORT,
            storage_state=str(state_path),
            record_video_dir=str(vid_dir),
            record_video_size=VIEWPORT,
        )
        page = ctx.new_page()
        page.add_init_script(CURSOR_INIT_JS)
        page.goto(f"{base_url}/a/neon-arcade", wait_until="networkidle")
        page.wait_for_selector("text=Your Clips", timeout=10000)

        # Scroll right to Your Clips so the clip player is front and center.
        page.locator("text=Your Clips").first.scroll_into_view_if_needed()
        time.sleep(0.8)

        # Click the clip video player to play briefly.
        video_el = page.locator("video").first
        smooth_click(page, video_el, pause_after=1.4)
        smooth_click(page, video_el, pause_after=0.4)

        # Click Upload to YouTube on the ready clip.
        upload_btn = page.get_by_role("button", name="Upload to YouTube").first
        smooth_click(page, upload_btn, pause_after=0.5)

        # Scroll to Your YouTube Uploads and watch live progress bar finish to Unlisted ✓.
        uploads_heading = page.locator("text=Your YouTube Uploads").first
        uploads_heading.scroll_into_view_if_needed()
        time.sleep(3.4)

        # Click Archive on one completed video.
        archive_btn = page.get_by_role("button", name="Archive", exact=True).first
        smooth_click(page, archive_btn, pause_after=0.7)

        # Click Archive All to archive the rest cleanly.
        archive_all = page.get_by_role("button", name="Archive All", exact=True)
        if archive_all.count() > 0:
            smooth_click(page, archive_all, pause_after=0.7)

        # Expand the collapsible Archived (3) section.
        archived_toggle = page.locator("button:has-text('Archived (')").first
        smooth_click(page, archived_toggle, pause_after=1.2)

        video_path = Path(page.video.path())
        ctx.close()
        encode_webp(video_path, OUT_DIR / "clip-upload-archive.webp", trim_start=0.7)
    finally:
        proc.terminate()
        proc.wait(timeout=5)


def record_flow_3_join_and_approve(browser, binary_path: Path, tmp_dir: Path) -> None:
    print("Recording Flow 3: Zero-PII join request & admin approval...")
    proc, base_url = start_demohub(binary_path)
    vid_dir = tmp_dir / "flow3"
    vid_dir.mkdir(parents=True, exist_ok=True)
    try:
        # Prepare both player (newplayer) and admin (owner) sessions in advance.
        p_auth = browser.new_context(viewport=VIEWPORT)
        p_page = sign_in_context(p_auth, base_url, "newplayer", "/a/neon-arcade")
        p_page.wait_for_selector("text=Request Access", timeout=10000)
        player_state = tmp_dir / "player_state.json"
        p_auth.storage_state(path=str(player_state))
        p_auth.close()

        a_auth = browser.new_context(viewport=VIEWPORT)
        a_page = sign_in_context(a_auth, base_url, "owner", "/admin/neon-arcade")
        a_page.wait_for_selector("text=PIU Phoenix Cab", timeout=10000)
        admin_state = tmp_dir / "admin_state.json"
        a_auth.storage_state(path=str(admin_state))
        a_auth.close()

        # Part A: New player submits display name & requests access.
        vid_a = vid_dir / "part_a"
        vid_a.mkdir(parents=True, exist_ok=True)
        ctx_p = browser.new_context(
            viewport=VIEWPORT,
            storage_state=str(player_state),
            record_video_dir=str(vid_a),
            record_video_size=VIEWPORT,
        )
        page_p = ctx_p.new_page()
        page_p.add_init_script(CURSOR_INIT_JS)
        page_p.goto(f"{base_url}/a/neon-arcade", wait_until="networkidle")
        page_p.wait_for_selector("text=Request Access", timeout=10000)
        time.sleep(0.8)

        name_input = page_p.locator("input[placeholder*='name' i], input[type='text']").first
        smooth_click(page_p, name_input, pause_after=0.2)
        name_input.fill("")
        name_input.type("DDR_Alex", delay=45)
        time.sleep(0.35)

        req_btn = page_p.get_by_role("button", name="Request Access")
        smooth_click(page_p, req_btn, pause_after=1.3)
        part_a_webm = Path(page_p.video.path())
        ctx_p.close()

        # Part B: Arcade admin opens /admin/neon-arcade and approves DDR_Alex.
        vid_b = vid_dir / "part_b"
        vid_b.mkdir(parents=True, exist_ok=True)
        ctx_a = browser.new_context(
            viewport=VIEWPORT,
            storage_state=str(admin_state),
            record_video_dir=str(vid_b),
            record_video_size=VIEWPORT,
        )
        page_a = ctx_a.new_page()
        page_a.add_init_script(CURSOR_INIT_JS)
        page_a.goto(f"{base_url}/admin/neon-arcade", wait_until="networkidle")
        page_a.wait_for_selector("text=DDR_Alex", timeout=10000)
        time.sleep(0.6)

        row_el = page_a.locator("text=DDR_Alex").first
        row_el.scroll_into_view_if_needed()
        time.sleep(0.6)

        approve_btn = page_a.get_by_role("button", name="Approve", exact=True).first
        smooth_click(page_a, approve_btn, pause_after=1.4)
        part_b_webm = Path(page_a.video.path())
        ctx_a.close()

        # Concat Part A + Part B cleanly with ffmpeg and encode to WebP.
        merged_mp4 = vid_dir / "merged.mp4"
        subprocess.run(
            [
                "ffmpeg",
                "-y",
                "-hide_banner",
                "-loglevel",
                "error",
                "-ss",
                "0.5",
                "-i",
                str(part_a_webm),
                "-ss",
                "0.5",
                "-i",
                str(part_b_webm),
                "-filter_complex",
                "[0:v]fps=10,scale=920:-2:flags=lanczos,setsar=1[v0];"
                "[1:v]fps=10,scale=920:-2:flags=lanczos,setsar=1[v1];"
                "[v0][v1]concat=n=2:v=1:a=0[v]",
                "-map",
                "[v]",
                "-c:v",
                "libx264",
                "-pix_fmt",
                "yuv420p",
                "-crf",
                "20",
                str(merged_mp4),
            ],
            check=True,
        )
        encode_webp(merged_mp4, OUT_DIR / "join-and-approve.webp", trim_start=0.0)
    finally:
        proc.terminate()
        proc.wait(timeout=5)


def main() -> None:
    tmp_dir = Path(tempfile.mkdtemp(prefix="stream-cab-demos-"))
    binary_path = tmp_dir / "demohub"
    try:
        print("Building demohub harness...")
        subprocess.run(
            ["go", "build", "-o", str(binary_path), "./scripts/record-demos/demohub"],
            cwd=str(ROOT),
            check=True,
        )
        chrome_path = shutil.which("google-chrome") or shutil.which("chromium")
        with sync_playwright() as p:
            browser = p.chromium.launch(
                executable_path=chrome_path,
                headless=True,
                args=["--no-sandbox", "--disable-gpu"],
            )
            record_flow_1_dvr_scrub_extract(browser, binary_path, tmp_dir)
            record_flow_2_clip_upload_archive(browser, binary_path, tmp_dir)
            record_flow_3_join_and_approve(browser, binary_path, tmp_dir)
            browser.close()
        print("All demos recorded successfully!")
    finally:
        shutil.rmtree(tmp_dir, ignore_errors=True)


if __name__ == "__main__":
    main()
