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

Along the bottom it shows a bubble per Freecanvas agent that is working or needs Andres, with
its avatar: white ring and moving dots while it works, amber when it is blocked on a prompt, red
with a "!" when it asked for attention. It polls the board's agent list (/api/darrow/agents) of every workspace (x-fc-workspace) with
a session it opens itself from ~/.config/hapticos/freecanvas.json ({"url": ..., "key": the
board's passphrase}, mode 0600). Without that file the bubbles stay off and the rest works.

Runs as the user service fondo-vivo.service. Stop it with: systemctl --user stop fondo-vivo
"""
import io
import json
import random
import threading
import time
import http.cookiejar
import math
import urllib.error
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
# agent bubbles (Freecanvas)
FC_CONFIG = Path.home() / ".config/hapticos/freecanvas.json"
AGENTS_POLL_SECONDS = 4
BUBBLE_FPS_MS = 160          # redraw rate while bubbles are shown (dots and ring pulse)
AV = 104                     # avatar diameter
MAX_BUBBLES = 8
AMBER = (1.0, 176 / 255, 32 / 255)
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


def avatar_surface(data):
    """JPEG/PNG bytes -> square cairo surface AV x AV (center crop)."""
    loader = GdkPixbuf.PixbufLoader()
    loader.write(data)
    loader.close()
    pb = loader.get_pixbuf()
    w, h = pb.get_width(), pb.get_height()
    side = min(w, h)
    pb = pb.new_subpixbuf((w - side) // 2, (h - side) // 2, side, side).scale_simple(AV, AV, GdkPixbuf.InterpType.BILINEAR)
    ok, png = pb.save_to_bufferv("png", [], [])
    return cairo.ImageSurface.create_from_png(io.BytesIO(png))


def render_bubbles(agents, faces, width, phase):
    """The bubble strip as PNG bytes, width x 190. agents: [{name, kind, url}] in display order."""
    W, H = width, 190
    surf = cairo.ImageSurface(cairo.FORMAT_ARGB32, W, H)
    cr = cairo.Context(surf)
    pad, gap = 34, 30
    shown = agents[:MAX_BUBBLES]
    extra = len(agents) - len(shown)
    cy = 22 + AV / 2
    for i, a in enumerate(shown):
        cx = pad + AV / 2 + i * (AV + gap)
        # soft shadow so the bubble reads over any video
        cr.set_source_rgba(0, 0, 0, 0.45)
        cr.arc(cx, cy + 4, AV / 2 + 10, 0, 2 * math.pi)
        cr.fill()
        # ring: working pulses white, blocked amber, attention red
        if a["kind"] == "atencion":
            col, alpha = RED, 1.0
        elif a["kind"] == "bloqueado":
            col, alpha = AMBER, 1.0
        else:
            col, alpha = FG, 0.55 + 0.45 * (0.5 + 0.5 * math.sin(phase * 2 * math.pi / 1.6))
        cr.set_source_rgba(*col, alpha)
        cr.arc(cx, cy, AV / 2 + 6, 0, 2 * math.pi)
        cr.fill()
        # avatar, or the initial if it is not downloaded yet
        cr.save()
        cr.arc(cx, cy, AV / 2, 0, 2 * math.pi)
        cr.clip()
        face = faces.get(a["url"])
        if face is not None:
            cr.set_source_surface(face, cx - AV / 2, cy - AV / 2)
            cr.paint()
        else:
            cr.set_source_rgb(*BG)
            cr.paint()
            ini = layout(cr, a["name"][:1].upper(), "Archivo Black, 44")
            iw, ih = ini.get_pixel_size()
            cr.set_source_rgb(*FG)
            cr.move_to(cx - iw / 2, cy - ih / 2)
            PangoCairo.show_layout(cr, ini)
        cr.restore()
        # badge: thinking dots while working, "!" for attention, "||" when blocked
        bx, by = cx + AV / 2 - 14, cy - AV / 2 + 10
        cr.set_source_rgb(*(col if a["kind"] != "trabajando" else BG))
        cr.arc(bx, by, 17, 0, 2 * math.pi)
        cr.fill()
        if a["kind"] == "trabajando":
            for d in range(3):
                up = max(0.0, math.sin((phase * 2 * math.pi / 1.2) - d * 0.9))
                cr.set_source_rgb(*FG)
                cr.arc(bx - 8 + d * 8, by + 2 - 4 * up, 2.6, 0, 2 * math.pi)
                cr.fill()
        else:
            mark = layout(cr, "!" if a["kind"] == "atencion" else "II", "JetBrains Mono, Bold 15")
            mw, mh = mark.get_pixel_size()
            cr.set_source_rgb(*BG)
            cr.move_to(bx - mw / 2, by - mh / 2)
            PangoCairo.show_layout(cr, mark)
        # name tag under the bubble, in the panel's mono
        tag = layout(cr, a["name"].upper(), "JetBrains Mono, Bold 13", AV + gap - 6)
        tw, th = tag.get_pixel_size()
        tx, ty = cx - tw / 2, cy + AV / 2 + 14
        cr.set_source_rgba(*BG, 0.85)
        cr.rectangle(tx - 7, ty - 3, tw + 14, th + 6)
        cr.fill()
        cr.set_source_rgb(*FG)
        cr.move_to(tx, ty)
        PangoCairo.show_layout(cr, tag)
    if extra > 0:
        cx = pad + AV / 2 + len(shown) * (AV + gap)
        cr.set_source_rgba(*BG, 0.85)
        cr.arc(cx, cy, AV / 2 - 14, 0, 2 * math.pi)
        cr.fill()
        more = layout(cr, f"+{extra}", "Archivo Black, 26")
        mw, mh = more.get_pixel_size()
        cr.set_source_rgb(*FG)
        cr.move_to(cx - mw / 2, cy - mh / 2)
        PangoCairo.show_layout(cr, more)
    buf = io.BytesIO()
    surf.write_to_png(buf)
    return buf.getvalue()


class Freecanvas:
    """The board's agent list, through a session opened with its passphrase."""

    def __init__(self, conf):
        self.base = conf["url"].rstrip("/")
        self.key = conf["key"]
        self.jar = http.cookiejar.CookieJar()
        self.http = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(self.jar))

    def login(self):
        req = urllib.request.Request(self.base + "/api/darrow/session", data=json.dumps({"key": self.key}).encode(),
                                     headers={"content-type": "application/json"})
        self.http.open(req, timeout=5).read()

    def get(self, path, workspace=None):
        def once():
            req = urllib.request.Request(self.base + path, headers={"x-fc-workspace": workspace} if workspace else {})
            with self.http.open(req, timeout=15) as r:
                return json.load(r)
        try:
            return once()
        except urllib.error.HTTPError as e:
            if e.code != 401:
                raise
        self.login()   # the session lasts 30 days; log in again when it ends
        return once()

    def agents(self):
        """One list per workspace: each board office keeps its own agents."""
        spaces = [w["id"] for w in self.get("/api/darrow/workspaces").get("workspaces") or []] or ["principal"]
        return [self.get("/api/darrow/agents", w) for w in spaces]

    def image(self, path):
        with urllib.request.urlopen(self.base + path, timeout=5) as r:
            return r.read()


def who_shows(lists):
    """Agents to draw from every workspace: attention first, then blocked, then working;
    newest activity first."""
    out = []
    for data in lists:
        out += who_shows_one(data)
    order = {"atencion": 0, "bloqueado": 1, "trabajando": 2}
    out.sort(key=lambda a: str(a["t"]), reverse=True)   # newest first...
    out.sort(key=lambda a: order[a["kind"]])            # ...within each kind (sort is stable)
    return out


def who_shows_one(data):
    flags = data.get("attention") or {}
    out = []
    for a in data.get("agents") or []:
        if flags.get(a["name"]) or a.get("attention"):
            kind = "atencion"
        elif a.get("state") == "bloqueado":
            kind = "bloqueado"
        elif a.get("state") == "trabajando":
            kind = "trabajando"
        else:
            continue
        out.append({"name": a["name"], "kind": kind, "url": a.get("avatarUrl") or "", "t": a.get("lastActivity") or ""})
    return out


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
        # agent bubbles along the bottom, also hidden until someone works
        self.bubbles = Gst.ElementFactory.make("gdkpixbufoverlay", "bubbles")
        self.bubbles.set_property("alpha", 0.0)
        capas = Gst.Bin.new("capas")
        capas.add(self.overlay)
        capas.add(self.bubbles)
        self.overlay.link(self.bubbles)
        capas.add_pad(Gst.GhostPad.new("sink", self.overlay.get_static_pad("sink")))
        capas.add_pad(Gst.GhostPad.new("src", self.bubbles.get_static_pad("src")))
        self.player.set_property("video-filter", capas)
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
        self.shown_agents = []
        self.faces = {}
        self.bubbles_on = False
        self.phase0 = time.monotonic()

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

    def video_size(self):
        pad = self.overlay.get_static_pad("src")
        caps = pad.get_current_caps() if pad else None
        if caps and caps.get_size() > 0:
            st = caps.get_structure(0)
            ok, w = st.get_int("width")
            ok2, h = st.get_int("height")
            if ok and ok2:
                return w, h
        return 1280, 800

    def video_width(self):
        return self.video_size()[0]

    # ---- agent bubbles ----

    def agents_poller(self):
        try:
            conf = json.loads(FC_CONFIG.read_text())
            fc = Freecanvas(conf)
        except Exception as ex:
            print(f"fondo-vivo: sin burbujas ({FC_CONFIG}: {ex})", flush=True)
            return
        failing = False
        while True:
            try:
                shown = who_shows(fc.agents())
                for a in shown:
                    if a["url"] and a["url"] not in self.faces:
                        try:
                            self.faces[a["url"]] = avatar_surface(fc.image(a["url"]))
                        except Exception as ex:
                            print(f"fondo-vivo: avatar de {a['name']}: {ex}", flush=True)
                            self.faces[a["url"]] = None
                if failing:
                    print("fondo-vivo: Freecanvas contesta otra vez", flush=True)
                failing = False
            except Exception as ex:
                if not failing:
                    print(f"fondo-vivo: Freecanvas no contesta: {ex}", flush=True)
                failing = True
                shown = []   # a stale list would show agents as working when nobody knows
            GLib.idle_add(self.on_agents, shown)
            time.sleep(AGENTS_POLL_SECONDS)

    def on_agents(self, shown):
        self.shown_agents = shown
        return False

    def tick_bubbles(self):
        if not self.shown_agents:
            if self.bubbles_on:
                self.bubbles.set_property("alpha", 0.0)
                self.bubbles_on = False
            return True
        w, h = self.video_size()
        try:
            png = render_bubbles(self.shown_agents, self.faces, w, time.monotonic() - self.phase0)
            self.bubbles.set_property("offset-y", h - 190)
            self.bubbles.set_property("pixbuf", pixbuf_from_png(png))
        except Exception as ex:  # never let the bubbles take the wallpaper down
            print(f"fondo-vivo: burbujas fallo: {ex}", flush=True)
            return True
        if not self.bubbles_on:
            self.bubbles.set_property("alpha", 1.0)
            self.bubbles_on = True
        return True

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
        threading.Thread(target=self.agents_poller, daemon=True).start()
        GLib.timeout_add(BUBBLE_FPS_MS, self.tick_bubbles)
        try:
            self.loop.run()
        finally:
            self.player.set_state(Gst.State.NULL)


if __name__ == "__main__":
    Gst.init(None)
    FondoVivo().run()
