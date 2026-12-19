"""Verify native EPUB restore rules against the isolated local Grimmory instance.

Run after live_smoke.py. Only its generated test book/library is modified, using
REST. No SQL writes, production credentials, or external servers are used.
"""
import hashlib
import io
import json
from pathlib import Path
import secrets
import time
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET
import zipfile

from live_smoke import ADAPTER, DATA, UPSTREAM, request


def pdf_sample(book_id=0):
    content = f"BT /F1 20 Tf 40 720 Td (Isolated adapter PDF test {book_id}) Tj ET".encode()
    objects = [
        b"<< /Type /Catalog /Pages 2 0 R >>",
        b"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
        b"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
        b"<< /Length " + str(len(content)).encode() + b" >>\nstream\n" + content + b"\nendstream",
        b"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
    ]
    output = bytearray(b"%PDF-1.4\n")
    offsets = [0]
    for index, obj in enumerate(objects, 1):
        offsets.append(len(output))
        output += f"{index} 0 obj\n".encode() + obj + b"\nendobj\n"
    start = len(output)
    output += f"xref\n0 {len(offsets)}\n0000000000 65535 f \n".encode()
    for offset in offsets[1:]:
        output += f"{offset:010d} 00000 n \n".encode()
    output += f"trailer\n<< /Size {len(offsets)} /Root 1 0 R >>\nstartxref\n{start}\n%%EOF\n".encode()
    return bytes(output)


def upload_pdf(book_id, token):
    boundary = "adapter-test-" + secrets.token_hex(16)
    raw = (
        f'--{boundary}\r\nContent-Disposition: form-data; name="file"; filename="adapter-native-test.pdf"\r\n'
        "Content-Type: application/pdf\r\n\r\n"
    ).encode() + pdf_sample(book_id) + f"\r\n--{boundary}--\r\n".encode()
    req = urllib.request.Request(
        f"{UPSTREAM}/api/v1/books/{book_id}/files?isBook=true&bookType=PDF",
        raw,
        {"Authorization": "Bearer " + token, "Content-Type": "multipart/form-data; boundary=" + boundary},
    )
    with urllib.request.urlopen(req, timeout=90) as response:
        return json.load(response)


def sync_identity(data):
    with zipfile.ZipFile(io.BytesIO(data)) as archive:
        container = ET.fromstring(archive.read("META-INF/container.xml"))
        opf_path = container.find("{*}rootfiles/{*}rootfile").attrib["full-path"]
        package = ET.fromstring(archive.read(opf_path))
        return next(meta.attrib["content"] for meta in package.findall("{*}metadata/{*}meta")
                    if meta.attrib.get("name") == "legado:book-url")


def main():
    account = json.loads((DATA / "api-test-account.json").read_text(encoding="utf-8"))
    previous = json.loads((DATA / "api-test-result.json").read_text(encoding="utf-8"))
    assert account["username"] == "adapter_api_test", "Expected generated test credentials"
    jwt = request(UPSTREAM, "/api/v1/auth/login", account)[1]["accessToken"]
    book_id, file_id = previous["bookId"], previous["fileId"]
    book_path = f"/api/v1/books/{book_id}"
    detail = lambda: request(UPSTREAM, book_path, token=jwt)[1]
    book = detail()
    library_id = book["libraryId"]
    library_path = f"/api/v1/libraries/{library_id}"
    library = request(UPSTREAM, library_path, token=jwt)[1]
    assert library["name"].startswith("Adapter isolated test "), "Refusing to modify a non-test library"
    for path in library["paths"]:
        assert Path(path["path"]).resolve().is_relative_to((DATA / "library").resolve())
    original = {key: library.get(key) for key in (
        "name", "icon", "iconType", "paths", "watch", "formatPriority", "allowedFormats", "metadataSource", "organizationMode")}
    source_path = Path(book["primaryFile"]["filePath"])
    assert source_path.resolve().is_relative_to((DATA / "library").resolve())
    source_hash = hashlib.sha256(source_path.read_bytes()).hexdigest()
    token = request(ADAPTER, "/reader3/login", account)[1]["data"]["accessToken"]
    checked = []

    def priority(types):
        body = dict(original, formatPriority=types,
                    allowedFormats=list(dict.fromkeys((original.get("allowedFormats") or []) + ["EPUB", "PDF"])))
        request(UPSTREAM, library_path, body, token=jwt, method="PUT")

    try:
        priority(["EPUB", "PDF"])
        # Grimmory renames uploaded formats from the book's metadata. Reuse its
        # existing PDF on repeat runs; this book is verified as an isolated test.
        pdf = next((f for f in detail().get("alternativeFormats", []) if f["bookType"] == "PDF"), None)
        if pdf is None:
            pdf = upload_pdf(book_id, jwt)
        pdf_id = pdf["id"]
        book = detail()
        assert book["primaryFile"]["id"] == file_id
        assert any(f["id"] == pdf_id for f in book["alternativeFormats"])
        feed = ET.fromstring(request(ADAPTER, "/opds/catalog", token=token)[1])
        assert any(entry.find("{*}id").text.endswith(f":book:{book_id}") for entry in feed.findall("{*}entry"))
        _, acquired, headers = request(ADAPTER, f"/books/{book_id}/epub", token=token)
        assert not headers.get("X-Adapter-Sync-Status")
        identity = sync_identity(acquired)
        assert f"/files/{file_id}/" in identity
        checked.append("EPUB + PDF remains listed and downloadable")
        query = "?accessToken=" + urllib.parse.quote(token, safe="")

        def reader():
            return request(ADAPTER, "/reader3/getShelfBook" + query + "&url=" + urllib.parse.quote(identity, safe=""))[1]["data"]

        def save(index):
            assert request(ADAPTER, "/reader3/saveBookProgress" + query, dict(url=identity, index=index))[1]["isSuccess"]

        def upstream_progress(target_file, position, percent, href=None):
            payload = dict(bookFileId=target_file, positionData=position, progressPercent=percent)
            if href is not None:
                payload["positionHref"] = href
            request(UPSTREAM, "/api/v1/books/progress", dict(bookId=book_id, fileProgress=payload), token=jwt)

        cfi = "epubcfi(/6/4!/4/2[c2]/2/1:1)"
        # No artificial sleep: same-second updates must no longer pause sync.
        upstream_progress(file_id, cfi, 73.4, "EPUB/Text/b.xhtml#c2")
        before_pdf = reader()
        assert before_pdf["durChapterIndex"] == 2
        upstream_progress(pdf_id, "1", 98.9)
        assert reader()["durChapterIndex"] == 2
        checked.append("Immediate EPUB/PDF writes do not cause a timestamp pause")
        # MariaDB timestamps have second precision. Equal times may select the
        # older EPUB row for DTO enrichment, masking the shared percentage.
        # Make the PDF unequivocally latest before asserting this separate case.
        time.sleep(1.1)
        upstream_progress(pdf_id, "1", 98.9)
        aggregate = detail()
        assert aggregate["epubProgress"]["cfi"] == cfi
        assert abs(aggregate["epubProgress"]["percentage"] - 98.9) < 0.11
        after_pdf = reader()
        assert after_pdf["durChapterIndex"] == 2
        assert after_pdf.get("durChapterTime") == before_pdf.get("durChapterTime")
        save(2)
        saved = detail()["epubProgress"]
        assert saved["cfi"] == cfi
        assert saved["percentage"] < 98.8, "Copied the PDF aggregate percentage into EPUB progress"
        checked.append("PDF shared percentage does not replace the EPUB CFI or its observed position time")
        checked.append("Same-chapter save keeps CFI and estimates percentage from EPUB")

        priority(["PDF", "EPUB"])
        assert detail()["primaryFile"]["id"] == pdf_id
        response, nonprimary, new_headers = request(ADAPTER, f"/books/{book_id}/epub", token=token)
        assert response == 200 and not new_headers.get("X-Adapter-Sync-Status")
        assert sync_identity(nonprimary) == identity
        assert new_headers["ETag"] == headers["ETag"]
        status, part, _ = request(ADAPTER, f"/books/{book_id}/epub", token=token, headers={"Range": "bytes=0-31"})
        assert status == 206 and part == nonprimary[:32]
        save(1)
        saved = detail()["epubProgress"]
        assert not saved.get("cfi") and saved["href"].endswith("a.xhtml#c1")
        assert reader()["durChapterIndex"] == 1
        checked.append("PDF primary uses the selected non-primary EPUB; identity, ETag and Range stay valid")
        checked.append("Non-primary EPUB writes target its file ID and restore through aggregate progress")
        priority(["EPUB", "PDF"])
        assert sync_identity(request(ADAPTER, f"/books/{book_id}/epub", token=token)[1]) == identity
        assert hashlib.sha256(source_path.read_bytes()).hexdigest() == source_hash
        checked.append("Switching primary format back keeps selection and original EPUB bytes")
    finally:
        request(UPSTREAM, library_path, original, token=jwt, method="PUT")

    result = dict(bookId=book_id, epubFileId=file_id, pdfFileId=pdf_id, checked=checked,
                  checkedAt=time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
                  result="real local Grimmory 3.5.0 + MariaDB + current adapter passed",
                  librarySettingsRestored=True)
    destination = DATA / "native-rules-result.json"
    destination.write_text(json.dumps(result, indent=2), encoding="utf-8")
    for item in checked:
        print(item + ": passed", flush=True)
    print("Result:", destination, flush=True)


if __name__ == "__main__":
    main()
