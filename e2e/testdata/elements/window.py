"""A program of GTK 3 or 4 whose elements the tests of e2e/devices look for. Usage: window.py 3|4 x y

Each line on its standard input has it do something: "change" changes the text it shows, "fill" shows more
elements than one tree holds, "secret" shows a field for a password, "stall" has it
answer nothing for some seconds, "hang" nothing more. It writes "shown" once its window is there, and "pressed" when its button is."""

import sys
import threading
import time

import gi

version, x, y = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
gi.require_version("Gtk", version + ".0")
gi.require_version("Gdk", version + ".0")
from gi.repository import Gdk, GLib, Gtk  # noqa: E402

STYLE = b"""
* { transition: none; box-shadow: none; text-shadow: none; }
#press { background: #ff00ff; color: #ff00ff; border: none; border-radius: 0; outline: none; }
#many { font-size: 4px; }
"""


def add(box, child, whole=False):
    if version == "3":
        box.pack_start(child, whole, whole, 0)
    else:
        child.set_vexpand(whole)
        box.append(child)


def show(window, box):
    provider = Gtk.CssProvider()
    provider.load_from_data(STYLE)
    if version == "3":
        Gtk.StyleContext.add_provider_for_screen(Gdk.Screen.get_default(), provider, 800)
        window.add(box)
        window.move(x, y)
        window.show_all()
    else:
        Gtk.StyleContext.add_provider_for_display(Gdk.Display.get_default(), provider, 800)
        window.set_child(box)
        window.present()


def main():
    if version == "3":
        Gtk.init(None)
    else:
        Gtk.init()
    window = Gtk.Window(title="Elements")
    window.set_decorated(False)
    window.set_default_size(500, 400)
    box = Gtk.Box(orientation=Gtk.Orientation.VERTICAL)
    says = Gtk.Label(label="says 0")
    field = Gtk.Entry()
    secret = Gtk.Entry(visibility=False, text="a secret")
    secret.set_input_purpose(Gtk.InputPurpose.PASSWORD)
    check = Gtk.CheckButton(label="Check")
    press = Gtk.Button(label="Press", name="press", halign=Gtk.Align.START)
    press.set_margin_start(37)
    press.connect("clicked", lambda _: print("pressed", flush=True))
    unusable = Gtk.Button(label="Unusable", sensitive=False)
    gone = Gtk.Label(label="not shown")
    rows = Gtk.Box(orientation=Gtk.Orientation.VERTICAL)
    for row in range(100):
        add(rows, Gtk.Label(label=f"row {row}"))
    scrolled = Gtk.ScrolledWindow()
    if version == "3":
        scrolled.add(rows)
    else:
        scrolled.set_child(rows)
    for child in (says, field, secret, check, press, unusable, gone):
        add(box, child)
    add(box, scrolled, whole=True)
    show(window, box)
    gone.set_visible(False)
    secret.set_visible(False)
    changes = 0

    when = open("/tmp/when", "a", buffering=1)
    last = time.monotonic_ns()

    def tick():
        nonlocal last
        now = time.monotonic_ns()
        if now - last > 60_000_000:
            when.write(f"  main loop stood from {last} to {now}: {(now - last) // 1_000_000} ms\n")
        last = now
        return True

    GLib.timeout_add(10, tick)

    def do(what):
        when.write(f"  {what} at {time.monotonic_ns()}\n")
        does(what)
        when.write(f"  {what} done at {time.monotonic_ns()}\n")

    def does(what):
        nonlocal changes
        if what == "change":
            changes += 1
            says.set_label(f"says {changes}")
        elif what == "fill":
            # Each answer names the elements of one row, since a program is slow to list thousands at once.
            # The rows lie over one another: one scrolled out of sight is not read, and under each other
            # they were fewer than one tree holds.
            many = Gtk.Fixed(name="many")
            for at in range(42):
                row = Gtk.Box()
                for _ in range(100):
                    add(row, Gtk.Label(label="i"))
                many.put(row, 0, at)
            if version == "3":
                scrolled.remove(scrolled.get_child())
                scrolled.add(many)
                many.show_all()
            else:
                scrolled.set_child(many)
        elif what == "secret":
            secret.set_visible(True)
        elif what == "stall":
            time.sleep(3)
        elif what == "hang":
            time.sleep(3600)

    def listen():
        for line in sys.stdin:
            GLib.idle_add(do, line.strip())
        GLib.idle_add(loop.quit)

    loop = GLib.MainLoop()
    threading.Thread(target=listen, daemon=True).start()
    GLib.timeout_add(200, lambda: print("shown", flush=True))
    loop.run()


main()
