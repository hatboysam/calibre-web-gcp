"""Work around GCS FUSE metadata errors during cross-filesystem file moves.

Calibre-Web moves uploaded books from /tmp to the GCS FUSE mount with
shutil.move(). Because /tmp and /mnt/gcs are different filesystems, Python
falls back to copy2(), which copies the bytes and then calls copystat() to
replicate mode/timestamps. GCS FUSE can reject those metadata updates
(EPERM/EACCES/EINVAL/ENOTSUP), causing Calibre-Web to abort the move and record
the wrong book path even though the file was already written.

Ignoring metadata-copy failures only for destinations on the GCS mount keeps
the actual file contents and book paths intact.
"""

import errno
import os
import shutil

_ORIG_COPYSTAT = shutil.copystat
_IGNORABLE_ERRNOS = {
    errno.EPERM,
    errno.EACCES,
    errno.EINVAL,
    errno.ENOTSUP,
    getattr(errno, "EOPNOTSUPP", errno.ENOTSUP),
}


def _gcs_prefixes():
    prefixes = {"/mnt/gcs"}
    configured = os.environ.get("GCS_MOUNT_DIR")
    if configured:
        prefixes.add(os.path.abspath(configured))
    return tuple(prefixes)


def _is_under_gcs_mount(path):
    try:
        path = os.path.abspath(os.fspath(path))
    except TypeError:
        return False
    for prefix in _gcs_prefixes():
        if path == prefix or path.startswith(prefix + os.sep):
            return True
    return False


def _copystat_ignoring_gcs_metadata_errors(src, dst, *, follow_symlinks=True):
    try:
        return _ORIG_COPYSTAT(src, dst, follow_symlinks=follow_symlinks)
    except OSError as exc:
        if _is_under_gcs_mount(dst) and exc.errno in _IGNORABLE_ERRNOS:
            return None
        raise


shutil.copystat = _copystat_ignoring_gcs_metadata_errors
