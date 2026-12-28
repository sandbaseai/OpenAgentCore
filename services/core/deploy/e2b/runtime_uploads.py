"""Overlap independent Runtime part PUTs in the single-use E2B builder process."""
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
import re


@contextmanager
def parallel_parts(sdk):
    # e2b 2.51.0 signs one file at a time and creates a private transport per PUT.
    # Keep signing, metadata uploads and the final ordered instruction list in the SDK.
    upload, trigger = sdk.upload_file, sdk.trigger_build
    pending = []

    def drain():
        for name, future in pending:
            try:
                future.result()
            except Exception:
                # SDK exceptions can include the signed upload URL.
                raise RuntimeError(f"Upload failed for {name}") from None
            print(f"Uploaded '{name}'", flush=True)
        pending.clear()

    def submit(client, name, *args, **kwargs):
        if not isinstance(name, str) or not re.fullmatch(r'runtime\.part[0-9]{4}', name):
            drain()
            try:
                return upload(client, name, *args, **kwargs)
            except Exception:
                raise RuntimeError("Runtime file upload failed") from None
        pending.append((name, pool.submit(upload, client, name, *args, **kwargs)))
        if len(pending) == 4:
            drain()

    def start(*args, **kwargs):
        drain()  # The remaining COPY steps may all have hit the provider cache.
        return trigger(*args, **kwargs)

    def log(entry):
        if entry.message == 'All file uploads completed':
            drain()
        if not entry.message.startswith("Uploaded 'runtime.part"):
            print(entry.message, flush=True)

    with ThreadPoolExecutor(max_workers=4) as pool:
        sdk.upload_file, sdk.trigger_build = submit, start
        try:
            yield log
        finally:
            sdk.upload_file, sdk.trigger_build = upload, trigger
