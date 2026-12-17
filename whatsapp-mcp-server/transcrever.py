"""Transcreve áudios do WhatsApp localmente (faster-whisper, GPU se houver). Nada sai da máquina.

Uso (o MCP chama sozinho, sem janela):
    python transcrever.py <assistente.db> <id>|<chat_jid> [<id>|<chat_jid> ...]

Baixa o áudio pelo bridge (/api/download), transcreve e grava em assistente.db
(tabela transcricoes). Roda com o Python do sistema, onde o faster-whisper está instalado.
"""
import json
import sqlite3
import sys
import time
import urllib.request

BRIDGE = "http://localhost:8080/api/download"
MODELOS = [("large-v3-turbo", "cuda", "int8_float16"), ("medium", "cuda", "int8_float16"),
           ("small", "cuda", "int8_float16"), ("small", "cpu", "int8")]


def baixar(mid, chat):
    req = urllib.request.Request(BRIDGE, data=json.dumps({"message_id": mid, "chat_jid": chat}).encode(),
                                 headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=120) as r:
        res = json.loads(r.read())
    if not res.get("success"):
        raise RuntimeError(res.get("message"))
    return res["path"]


def decodificar(caminho):
    """ffmpeg -> PCM 16 kHz mono (evita o decodificador do PyAV, incompatível nesta máquina)."""
    import subprocess
    import numpy as np
    pcm = subprocess.run(["ffmpeg", "-nostdin", "-loglevel", "error", "-i", caminho, "-f", "s16le",
                          "-ac", "1", "-ar", "16000", "-"], capture_output=True, check=True,
                         creationflags=0x08000000).stdout
    return np.frombuffer(pcm, np.int16).astype(np.float32) / 32768.0


def carregar_modelo():
    from faster_whisper import WhisperModel
    erro = None
    for nome, dev, ct in MODELOS:
        try:
            return WhisperModel(nome, device=dev, compute_type=ct), f"{nome}/{dev}"
        except Exception as e:  # modelo não baixado, sem GPU, sem memória...
            erro = e
    raise RuntimeError(f"nenhum modelo carregou: {erro}")


def main():
    db, pares = sys.argv[1], sys.argv[2:]
    conn = sqlite3.connect(db, timeout=10)
    conn.execute("""CREATE TABLE IF NOT EXISTS transcricoes (
        msg_id TEXT, chat_jid TEXT, texto TEXT, idioma TEXT, segundos REAL, modelo TEXT, criado TEXT,
        PRIMARY KEY (msg_id, chat_jid))""")
    modelo, nome_modelo = None, ""
    for par in pares:
        mid, chat = par.split("|", 1)
        if conn.execute("SELECT 1 FROM transcricoes WHERE msg_id=? AND chat_jid=?", (mid, chat)).fetchone():
            continue
        try:
            caminho = baixar(mid, chat)
            if modelo is None:
                modelo, nome_modelo = carregar_modelo()
            t = time.time()
            audio = decodificar(caminho)
            try:
                segs, info = modelo.transcribe(audio, language="pt", vad_filter=True, beam_size=5)
                texto = " ".join(s.text.strip() for s in segs).strip()
            except RuntimeError as e:  # GPU sem cuBLAS/cuDNN: cai para CPU
                if "cublas" not in str(e).lower() and "cudnn" not in str(e).lower() and "cuda" not in str(e).lower():
                    raise
                from faster_whisper import WhisperModel
                modelo, nome_modelo = WhisperModel("small", device="cpu", compute_type="int8"), "small/cpu"
                segs, info = modelo.transcribe(audio, language="pt", vad_filter=True, beam_size=5)
                texto = " ".join(s.text.strip() for s in segs).strip()
            conn.execute("INSERT OR REPLACE INTO transcricoes VALUES (?,?,?,?,?,?,datetime('now','localtime'))",
                         (mid, chat, texto, info.language, round(info.duration, 1), nome_modelo))
            conn.commit()
            print(json.dumps({"id": mid, "ok": True, "seg": round(time.time() - t, 1)}), flush=True)
        except Exception as e:
            print(json.dumps({"id": mid, "ok": False, "erro": str(e)[:200]}), flush=True)


if __name__ == "__main__":
    main()
