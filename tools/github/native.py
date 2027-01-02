"""Draw the same card with the system frameworks when Chromium is unavailable."""
import ctypes as ct

from card import BG


def framework(name):
    return ct.CDLL(f"/System/Library/Frameworks/{name}.framework/{name}")


cf = framework("CoreFoundation")
cg = framework("CoreGraphics")
text = framework("CoreText")
image = framework("ImageIO")
Ptr, Int, Float, Bool = ct.c_void_p, ct.c_long, ct.c_double, ct.c_bool


class Rect(ct.Structure):
    _fields_ = [(name, Float) for name in ("x", "y", "width", "height")]


def bind(lib, name, result, *args):
    func = getattr(lib, name)
    func.restype, func.argtypes = result, args
    return func


release = bind(cf, "CFRelease", None, Ptr)
string = bind(cf, "CFStringCreateWithCString", Ptr, Ptr, ct.c_char_p, ct.c_uint32)
data = bind(cf, "CFDataCreate", Ptr, Ptr, ct.c_char_p, Int)
buffer = bind(cf, "CFDataCreateMutable", Ptr, Ptr, Int)
length = bind(cf, "CFDataGetLength", Int, Ptr)
pointer = bind(cf, "CFDataGetBytePtr", Ptr, Ptr)
dictionary = bind(cf, "CFDictionaryCreateMutable", Ptr, Ptr, Int, Ptr, Ptr)
put = bind(cf, "CFDictionarySetValue", None, Ptr, Ptr, Ptr)
attributed = bind(cf, "CFAttributedStringCreate", Ptr, Ptr, Ptr, Ptr)
font = bind(text, "CTFontCreateWithName", Ptr, Ptr, Float, Ptr)
line = bind(text, "CTLineCreateWithAttributedString", Ptr, Ptr)
measure = bind(text, "CTLineGetTypographicBounds", Float, Ptr, Ptr, Ptr, Ptr)
draw_line = bind(text, "CTLineDraw", None, Ptr, Ptr)
rgb = bind(cg, "CGColorSpaceCreateDeviceRGB", Ptr)
bitmap = bind(cg, "CGBitmapContextCreate", Ptr, Ptr, Int, Int, Int, Int, Ptr, ct.c_uint32)
snapshot = bind(cg, "CGBitmapContextCreateImage", Ptr, Ptr)
save = bind(cg, "CGContextSaveGState", None, Ptr)
restore = bind(cg, "CGContextRestoreGState", None, Ptr)
scale = bind(cg, "CGContextScaleCTM", None, Ptr, Float, Float)
move = bind(cg, "CGContextTranslateCTM", None, Ptr, Float, Float)
position = bind(cg, "CGContextSetTextPosition", None, Ptr, Float, Float)
color = bind(cg, "CGContextSetRGBFillColor", None, Ptr, Float, Float, Float, Float)
fill = bind(cg, "CGContextFillRect", None, Ptr, Rect)
rounded = bind(cg, "CGPathCreateWithRoundedRect", Ptr, Rect, Float, Float, Ptr)
add_path = bind(cg, "CGContextAddPath", None, Ptr, Ptr)
clip = bind(cg, "CGContextClip", None, Ptr)
draw_image = bind(cg, "CGContextDrawImage", None, Ptr, Rect, Ptr)
source = bind(image, "CGImageSourceCreateWithData", Ptr, Ptr, Ptr)
decode = bind(image, "CGImageSourceCreateImageAtIndex", Ptr, Ptr, Int, Ptr)
destination = bind(image, "CGImageDestinationCreateWithData", Ptr, Ptr, Ptr, Int, Ptr)
append_image = bind(image, "CGImageDestinationAddImage", None, Ptr, Ptr, Ptr)
finish = bind(image, "CGImageDestinationFinalize", Bool, Ptr)


def checked(ref):
    if not ref:
        raise RuntimeError("系统绘图失败")
    return ref


def utf8(value):
    return checked(string(None, value.encode(), 0x08000100))


def draw_text(ctx, block, bottom):
    family = utf8("HelveticaNeue-Bold" if block.bold else "HelveticaNeue")
    face = checked(font(family, block.size, None))
    attrs = checked(dictionary(None, 0, None, None))
    put(attrs, Ptr.in_dll(text, "kCTFontAttributeName"), face)
    put(attrs, Ptr.in_dll(text, "kCTForegroundColorFromContextAttributeName"),
        Ptr.in_dll(cf, "kCFBooleanTrue"))
    value = utf8(block.text)
    content = checked(attributed(None, value, attrs))
    row = checked(line(content))
    ascent, descent = Float(), Float()
    width = measure(row, ct.byref(ascent), ct.byref(descent), None)
    ratio = min(1, block.w / max(1, width))
    x = block.x + (block.w - width * ratio) / 2 if block.center else block.x
    move(ctx, x, bottom + (block.h - ascent.value + descent.value) / 2)
    scale(ctx, ratio, 1)
    position(ctx, 0, 0)
    draw_line(row, ctx)
    for ref in (row, content, value, attrs, face, family):
        release(ref)


def draw_photo(ctx, rect, photo):
    blob = checked(data(None, photo, len(photo)))
    src = source(blob, None)
    if src:
        avatar = decode(src, 0, None)
        if avatar:
            fill(ctx, rect)
            draw_image(ctx, rect, avatar)
            release(avatar)
        release(src)
    release(blob)


def paint(ctx, block, height):
    bottom = height - block.y - block.h
    rect = Rect(block.x, bottom, block.w, block.h)
    color(ctx, *(c / 255 for c in bytes.fromhex(block.color[1:])), 1)
    if block.size:
        draw_text(ctx, block, bottom)
        return
    if block.radius:
        r = min(block.radius, block.w / 2, block.h / 2)
        path = checked(rounded(rect, r, r, None))
        add_path(ctx, path)
        clip(ctx)
        release(path)
    if block.photo:
        draw_photo(ctx, rect, block.photo)
    else:
        fill(ctx, rect)


def draw(card):
    space = checked(rgb())
    # kCGImageAlphaPremultipliedLast, two device pixels per CSS pixel.
    ctx = checked(bitmap(None, 2 * card.width, 2 * card.height, 8, 0, space, 1))
    scale(ctx, 2, 2)
    color(ctx, *(c / 255 for c in bytes.fromhex(BG[1:])), 1)
    fill(ctx, Rect(0, 0, card.width, card.height))
    for block in card.blocks:
        save(ctx)
        paint(ctx, block, card.height)
        restore(ctx)
    picture = checked(snapshot(ctx))
    output = checked(buffer(None, 0))
    kind = utf8("public.png")
    dest = checked(destination(output, kind, 1, None))
    append_image(dest, picture, None)
    if not finish(dest):
        raise RuntimeError("PNG 编码失败")
    png = ct.string_at(pointer(output), length(output))
    for ref in (dest, kind, output, picture, ctx, space):
        release(ref)
    return png
