# py_watchdog.py: Python watchdog's default Observer (FSEventsObserver on macOS).
# Usage: uv run --with watchdog python py_watchdog.py <dir> <log>
import sys
import time

from watchdog.events import FileSystemEventHandler
from watchdog.observers import Observer

directory, log = sys.argv[1], sys.argv[2]


def append(line):
    with open(log, "a") as f:
        f.write(line + "\n")


class Handler(FileSystemEventHandler):
    def on_any_event(self, event):
        append(f"{event.event_type} {event.src_path}")


observer = Observer()
observer.schedule(Handler(), directory, recursive=True)
observer.start()
append(f"READY observer={type(observer).__name__}")
while True:
    time.sleep(3600)
