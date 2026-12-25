"""Work around GCS FUSE quirks in Calibre-Web file operations.

1. Uploads: Calibre-Web moves uploaded books from /tmp to the GCS FUSE mount
   with shutil.move(). Because /tmp and /mnt/gcs are different filesystems,
   Python falls back to copy2(), which copies the bytes and then calls
   copystat() to replicate mode/timestamps. GCS FUSE can reject those metadata
   updates (EPERM/EACCES/EINVAL/ENOTSUP), causing Calibre-Web to abort the move
   and record the wrong book path even though the file was already written.

2. Deletions: GCS FUSE directories are virtual/implicit. After Calibre-Web
   deletes all files inside a book folder, the folder can disappear immediately;
   the following shutil.rmtree()/os.listdir() then raises FileNotFoundError and
   deletion is reported as failed even though the files are gone.

Ignoring metadata-copy failures and treating a vanished directory as empty are
limited to destinations under the GCS mount so normal filesystem behavior is
preserved everywhere else.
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


_ORIG_RMTREE = shutil.rmtree
_ORIG_LISTDIR = os.listdir


def _rmtree_ignoring_vanished_gcs_dir(path, *args, **kwargs):
    try:
        return _ORIG_RMTREE(path, *args, **kwargs)
    except FileNotFoundError:
        if _is_under_gcs_mount(path):
            return None
        raise


def _listdir_missing_gcs_dir_is_empty(path="."):
    try:
        return _ORIG_LISTDIR(path)
    except FileNotFoundError:
        if _is_under_gcs_mount(path):
            return []
        raise


shutil.rmtree = _rmtree_ignoring_vanished_gcs_dir
os.listdir = _listdir_missing_gcs_dir_is_empty
