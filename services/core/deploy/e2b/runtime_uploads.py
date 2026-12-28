"""Overlap independent Runtime part PUTs in the single-use E2B builder process."""
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager, nullcontext
import gzip
import re
import tarfile
import tempfile
import time


PART = re.compile(r'runtime\.part[0-9]{4}')


def stable_stream(original):
    # The SDK cache key excludes timestamps and ownership. Normalize the same
    # fields in the gateway's byte-level digest, including the gzip header.
    def stream(name, root, ignores, follow, compress):
        if not isinstance(name, str) or not PART.fullmatch(name):
            return original(name, root, ignores, follow, compress)
        result = tempfile.TemporaryFile()
        try:
            with original(name, root, ignores, follow, False) as source, \
                    tarfile.open(fileobj=source, mode='r:') as src, \
                    gzip.GzipFile(fileobj=result, mode='wb', mtime=0) if compress else nullcontext(result) as out, \
                    tarfile.open(fileobj=out, mode='w') as dst:
                members = src.getmembers()
                if len(members) != 1 or not members[0].isfile() or members[0].name != name:
                    raise ValueError('Unexpected Runtime part archive')
                entry = members[0]
                data = src.extractfile(entry)
                entry.uid = entry.gid = entry.mtime = 0
                entry.uname = entry.gname = ''
                entry.pax_headers = {}
                with data:
                    dst.addfile(entry, data)
            result.seek(0)
            return result
        except BaseException:
            result.close()
            raise
    return stream


def upload_part(upload, client, name, *args, **kwargs):
    for attempt in range(2):
        try:
            return upload(client, name, *args, **kwargs)
        except Exception as exc:
            # SDK 2.51 wraps HTTPStatusError in FileUploadException.
            response = getattr(exc.__context__, 'response', None)
            if attempt or getattr(response, 'status_code', None) != 503:
                raise
            time.sleep(2)



@contextmanager
def parallel_parts(sdk, build_api):
    # e2b 2.51.0 signs one file at a time and creates a private transport per PUT.
    # Keep signing, metadata uploads and the final ordered instruction list in the SDK.
    upload, trigger = sdk.upload_file, sdk.trigger_build
    original_stream = build_api.tar_file_stream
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
        if not isinstance(name, str) or not PART.fullmatch(name):
            drain()
            try:
                return upload(client, name, *args, **kwargs)
            except Exception:
                raise RuntimeError("Runtime file upload failed") from None
        pending.append((name, pool.submit(upload_part, upload, client, name, *args, **kwargs)))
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

    try:
        with ThreadPoolExecutor(max_workers=4) as pool:
            build_api.tar_file_stream = stable_stream(original_stream)
            sdk.upload_file, sdk.trigger_build = submit, start
            yield log
    finally:
        build_api.tar_file_stream = original_stream
        sdk.upload_file, sdk.trigger_build = upload, trigger
