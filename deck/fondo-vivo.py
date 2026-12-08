#!/usr/bin/env python3
"""Fullscreen looping video for vigia's screen, so a static desktop is never left on the panel.

GNOME has no video wallpaper, so this plays the loops in ~/.local/share/fondos fullscreen with
GStreamer (playbin3 + waylandsink) and switches to another loop every few minutes.
A GTK4 Picture/MediaFile version froze on its first frame on this Deck (GNOME 51), measured
2026-12-07 with kmsgrab: identical frames and 0 CPU; waylandsink does advance.

On top of the video it draws a banner with whatever the haptics panel (HAPTICAvox, :8484) is
playing and who sent it, in the panel's look. It polls /api/v1/estado; the "pantalla" field
there (a switch in the panel's API section) turns the banner on or off for everyone.
The banner lives inside this pipeline (gdkpixbufoverlay), because GNOME Wayland gives no way to
keep a separate window above a fullscreen one.

Runs as the user service fondo-vivo.service. Stop it with: systemctl --user stop fondo-vivo
"""
import io
import json
import random
import threading
import time
import urllib.request
from pathlib import Path

import gi

gi.require_version("Gst", "1.0")
gi.require_version("GdkPixbuf", "2.0")
gi.require_version("Pango", "1.0")
gi.require_version("PangoCairo", "1.0")
import cairo  # noqa: E402
from gi.repository import GdkPixbuf, GLib, Gst, Pango, PangoCairo  # noqa: E402

FOLDER = Path.home() / ".local/share/fondos"
SWITCH_SECONDS = 5 * 60
# If the playback position stops moving for this long, exit so systemd restarts us.
# After a reboot the player could come up before GNOME settled and stay on one frame.
STALL_SECONDS = 20

ESTADO_URL = "http://127.0.0.1:8484/api/v1/estado"
POLL_SECONDS = 0.15
LINGER_SECONDS = 3.0  # keep the last banner a moment after the sound ends

# panel palette
BG = (10 / 255, 10 / 255, 10 / 255)
FG = (234 / 255, 234 / 255, 234 / 255)
DIM = (122 / 255, 122 / 255, 122 / 255)
RED = (1.0, 42 / 255, 42 / 255)
TIPOS = {"voz": "VOZ", "midi": "MIDI", "latido": "PULSO", "prueba": "PRUEBA", "nota": "NOTA", "aviso": "AVISO"}


def mmss(s):
    s = max(0, int(s))
    return f"{s // 60}:{s % 60:02d}"


def quien(origen):
    o = (origen or "").strip()
    if not o or o == "panel":
        return "PANEL"
    if o.endswith(" (mcp)"):
        o = o[: -len(" (mcp)")]
    return o.upper()


def layout(cr, text, font, width=None, wrap=False, lines=1):
    lay = PangoCairo.create_layout(cr)
    lay.set_font_description(Pango.FontDescription.from_string(font))
    lay.set_text(text, -1)
    if width:
        lay.set_width(int(width * Pango.SCALE))
        lay.set_ellipsize(Pango.EllipsizeMode.END)
        if wrap:
            lay.set_wrap(Pango.WrapMode.WORD_CHAR)
            lay.set_height(-lines)
    return lay


def render_banner(e, width):
    """The banner as PNG bytes, width x 210, in the panel's look."""
    W, H = width, 210
    surf = cairo.ImageSurface(cairo.FORMAT_ARGB32, W, H)
    cr = cairo.Context(surf)
    cr.set_source_rgba(*BG, 0.93)
    cr.paint()

    pad = 34
    # row 1: masthead, sender tag, type, live readout and clock
    cr.set_source_rgb(*DIM)
    l = layout(cr, "[ VIGIA / HAPTICA·VOX ]", "JetBrains Mono, 13")
    cr.move_to(pad, 22)
    PangoCairo.show_layout(cr, l)
    x = pad + l.get_pixel_size()[0] + 18

    tag = layout(cr, "VIA " + quien(e.get("origen")), "JetBrains Mono, Bold 13")
    tw, th = tag.get_pixel_size()
    cr.set_source_rgb(*RED)
    cr.rectangle(x, 18, tw + 16, th + 8)
    cr.fill()
    cr.set_source_rgb(*BG)
    cr.move_to(x + 8, 22)
    PangoCairo.show_layout(cr, tag)
    x += tw + 16 + 16

    cr.set_source_rgb(*RED)
    t = layout(cr, TIPOS.get(e.get("tipo"), (e.get("tipo") or "").upper()), "JetBrains Mono, Bold 13")
    cr.move_to(x, 22)
    PangoCairo.show_layout(cr, t)

    ln = e.get("len") or 0
    clock = f"{mmss(e.get('pos', 0))} / {mmss(ln)}" if ln else mmss(e.get("pos", 0))
    izq, der = e.get("izq") or "--", e.get("der") or "--"
    right = layout(cr, f"IZQ {izq}   DER {der}   {clock}", "JetBrains Mono, 13")
    cr.set_source_rgb(*DIM)
    cr.move_to(W - pad - right.get_pixel_size()[0], 22)
    PangoCairo.show_layout(cr, right)

    # row 2: the message itself
    titulo = (e.get("titulo") or "").strip()
    if e.get("tipo") == "voz":
        body = layout(cr, "« " + titulo + " »", "Playfair Display, Bold Italic 32", W - 2 * pad, wrap=True, lines=2)
    else:
        body = layout(cr, titulo.replace("-", " ").upper(), "Archivo Black, 46", W - 2 * pad)
    _, bh = body.get_pixel_size()
    cr.set_source_rgb(*FG)
    cr.move_to(pad, 60 + max(0, (118 - bh) / 2))
    PangoCairo.show_layout(cr, body)

    # progress bar + red rule
    cr.set_source_rgba(1, 1, 1, 0.12)
    cr.rectangle(pad, H - 22, W - 2 * pad, 4)
    cr.fill()
    if ln:
        cr.set_source_rgb(*FG)
        cr.rectangle(pad, H - 22, (W - 2 * pad) * min(1.0, e.get("pos", 0) / ln), 4)
        cr.fill()
    cr.set_source_rgb(*RED)
    cr.rectangle(0, H - 3, W, 3)
    cr.fill()

    # CRT scanlines, like the page
    cr.set_source_rgba(0, 0, 0, 0.22)
    for y in range(0, H, 4):
        cr.rectangle(0, y + 2, W, 2)
    cr.fill()

    buf = io.BytesIO()
    surf.write_to_png(buf)
    return buf.getvalue()


def pixbuf_from_png(data):
    loader = GdkPixbuf.PixbufLoader.new_with_type("png")
    loader.write(data)
    loader.close()
    return loader.get_pixbuf()


class FondoVivo:
    def __init__(self):
        self.clips = sorted(FOLDER.glob("*.mp4"))
        if not self.clips:
            raise SystemExit(f"no hay videos en {FOLDER}")
        self.current = None
        self.switch_due = False
        self.player = Gst.ElementFactory.make("playbin3", "player")
        sink = Gst.ElementFactory.make("waylandsink", "sink")
        sink.set_property("fullscreen", True)
        self.player.set_property("video-sink", sink)
        self.player.set_property("mute", True)
        # banner overlay, hidden until something plays
        self.overlay = Gst.ElementFactory.make("gdkpixbufoverlay", "banner")
        self.overlay.set_property("alpha", 0.0)
        self.overlay.set_property("offset-x", 0)
        self.overlay.set_property("offset-y", 0)
        self.player.set_property("video-filter", self.overlay)
        # Queue the next uri just before the current one ends: gapless loop, no black frame
        self.player.connect("about-to-finish", self.on_about_to_finish)
        bus = self.player.get_bus()
        bus.add_signal_watch()
        bus.connect("message::error", self.on_error)
        self.loop = GLib.MainLoop()
        self.last_pos = None
        self.stalled_checks = 0
        self.last_key = None
        self.last_seen = 0.0
        self.visible = False

    # ---- video ----

    def pick(self):
        choices = [c for c in self.clips if c != self.current] or self.clips
        self.current = random.choice(choices)
        print(f"fondo-vivo: reproduciendo {self.current.name}", flush=True)
        return self.current.as_uri()

    def on_about_to_finish(self, player):
        if self.switch_due:
            self.switch_due = False
            uri = self.pick()
        else:
            uri = self.current.as_uri()
        player.set_property("uri", uri)

    def request_switch(self):
        self.switch_due = True
        return True

    def check_stall(self):
        ok, pos = self.player.query_position(Gst.Format.TIME)
        if ok and pos != self.last_pos:
            self.last_pos = pos
            self.stalled_checks = 0
            return True
        self.stalled_checks += 1
        if self.stalled_checks >= 2:
            print("fondo-vivo: la reproduccion no avanza, reiniciando", flush=True)
            self.player.set_state(Gst.State.NULL)
            self.loop.quit()
            raise SystemExit(1)
        return True

    def on_error(self, _bus, msg):
        err, dbg = msg.parse_error()
        print(f"fondo-vivo: error {err.message} ({dbg})", flush=True)
        self.loop.quit()
        raise SystemExit(1)

    def video_width(self):
        pad = self.overlay.get_static_pad("src")
        caps = pad.get_current_caps() if pad else None
        if caps and caps.get_size() > 0:
            ok, w = caps.get_structure(0).get_int("width")
            if ok:
                return w
        return 1280

    # ---- banner ----

    def poller(self):
        while True:
            try:
                with urllib.request.urlopen(ESTADO_URL, timeout=1) as r:
                    e = json.load(r)
            except Exception:
                e = None
            GLib.idle_add(self.on_estado, e)
            time.sleep(POLL_SECONDS)

    def on_estado(self, e):
        now = time.monotonic()
        activo = bool(e and e.get("tipo")) and e.get("pantalla", True)
        if activo:
            self.last_seen = now
            w = self.video_width()
            key = (e.get("tipo"), e.get("titulo"), e.get("origen"), e.get("izq"), e.get("der"),
                   round(e.get("pos", 0), 1), e.get("len"), w)
            if key != self.last_key:
                self.last_key = key
                try:
                    self.overlay.set_property("pixbuf", pixbuf_from_png(render_banner(e, w)))
                except Exception as ex:  # never let the banner take the wallpaper down
                    print(f"fondo-vivo: banner fallo: {ex}", flush=True)
                    return False
            if not self.visible:
                self.overlay.set_property("alpha", 1.0)
                self.visible = True
        elif self.visible:
            off = e is not None and not e.get("pantalla", True)
            if off or now - self.last_seen > LINGER_SECONDS:
                self.overlay.set_property("alpha", 0.0)
                self.visible = False
                self.last_key = None
        return False

    def run(self):
        self.player.set_property("uri", self.pick())
        self.player.set_state(Gst.State.PLAYING)
        GLib.timeout_add_seconds(SWITCH_SECONDS, self.request_switch)
        GLib.timeout_add_seconds(STALL_SECONDS // 2, self.check_stall)
        threading.Thread(target=self.poller, daemon=True).start()
        try:
            self.loop.run()
        finally:
            self.player.set_state(Gst.State.NULL)


if __name__ == "__main__":
    Gst.init(None)
    FondoVivo().run()
