#!/usr/bin/env python3
"""
ArxivLens — Embedder Internal HTTP API
Provides low-latency embedding and cross-encoder reranking over HTTP for the Go Query Service.
Endpoints:
  POST /internal/embed   {"texts": [...], "is_query": bool} -> {"vectors": [[...]]}
  POST /internal/rerank  {"query": "...", "passages": [...]} -> {"scores": [...]} (cross-encoder; 503 if not loaded)
  POST /internal/verify  {"pairs": [{"claim": "...", "passage": "..."}]} -> {"scores": [...]} (P(entailment))
  POST /internal/ingest  {"arxiv_id": "...", "version": 1, "pdf_storage_key": "..."}
                         -> {"status", "arxiv_id", "sections", "chunks", "embeddings"} (on-demand chunk + embed of one paper)
  GET  /healthz          -> {"status": "ok"}
"""

import logging
import os
import threading
import time
from typing import List, Optional, Sequence, Tuple
from fastapi import FastAPI, HTTPException
from pydantic import BaseModel

import torch
from transformers import AutoTokenizer, AutoModelForSequenceClassification
from scripts.m0_skeleton import BGEEmbedder
from services.embedder import verify as nli
from services.embedder.precision import rerank_fp16
from services.common.config import config

logging.basicConfig(level=logging.INFO, format="%(asctime)s [%(levelname)s] %(message)s")
logger = logging.getLogger("embedder-api")

app = FastAPI(title="ArxivLens Embedder & Reranker API", version="1.0.0")

# Initialize model singletons on startup
embedder: Optional[BGEEmbedder] = None
reranker_tokenizer = None
reranker_model = None
# NLI cross-encoder for citation support (/internal/verify). None: the endpoint answers 503 and the query
# service fails closed (verification_unavailable).
nli_tokenizer = None
nli_model = None
nli_entail_idx = None
NLI_MODEL = os.getenv("ARXIVLENS_NLI_MODEL", nli.DEFAULT_NLI_MODEL)

# Cross-encoder input limit. Lowering it changes scores and ranking, so it needs an ADR (AI-9).
RERANK_MAX_LENGTH = 512
# Pairs are scored in length-sorted batches of this size to cut padding; scores go back in input order.
RERANK_BATCH_SIZE = 8


def _torch_threads() -> int:
    """CPU threads for torch: EMBEDDER_TORCH_THREADS if set to a positive int, else the cores this process may use."""
    raw = os.getenv("EMBEDDER_TORCH_THREADS", "").strip()
    if raw:
        try:
            n = int(raw)
            if n > 0:
                return n
        except ValueError:
            pass
        logger.warning(f"Ignoring invalid EMBEDDER_TORCH_THREADS={raw!r}")
    try:
        return max(1, len(os.sched_getaffinity(0)))
    except AttributeError:  # not available on macOS
        return max(1, os.cpu_count() or 1)


def score_pairs(tokenizer, model, query: str, passages: Sequence[str],
                batch_size: int = RERANK_BATCH_SIZE) -> Tuple[List[float], dict]:
    """Cross-encoder sigmoid scores for (query, passage) pairs, returned in input order.

    Same tokenization (truncation, max_length) and model call as a single padded batch, but pairs are
    sorted by token length and scored in batches so short pairs aren't padded to the longest one.
    Returns (scores, stats); stats holds counts and timings only, never text.
    """
    t0 = time.perf_counter()
    pairs = [[query, p] for p in passages]
    lengths = [len(ids) for ids in
               tokenizer(pairs, truncation=True, max_length=RERANK_MAX_LENGTH)["input_ids"]]
    order = sorted(range(len(pairs)), key=lambda i: lengths[i])  # stable: ties keep input order
    batches = []
    for start in range(0, len(order), batch_size):
        idx = order[start:start + batch_size]
        inputs = tokenizer([pairs[i] for i in idx], padding=True, truncation=True,
                           return_tensors="pt", max_length=RERANK_MAX_LENGTH)
        # Same device as the model (#43: MPS/CUDA when the embedder has one). BatchEncoding has .to().
        device = getattr(model, "device", None)
        if device is not None and hasattr(inputs, "to"):
            inputs = inputs.to(device)
        batches.append((idx, inputs))
    t1 = time.perf_counter()

    scores = [0.0] * len(pairs)
    padded_tokens = 0
    with torch.inference_mode():
        for idx, inputs in batches:
            logits = model(**inputs, return_dict=True).logits.view(-1, ).float()
            probs = torch.sigmoid(logits).tolist()
            for i, prob in zip(idx, probs):
                scores[i] = float(prob)  # back to input order
            padded_tokens += int(inputs["input_ids"].shape[0]) * int(inputs["input_ids"].shape[1])
    t2 = time.perf_counter()

    stats = {
        "passages": len(pairs),
        "batches": len(batches),
        "max_len": max(lengths) if lengths else 0,
        "tokens": sum(lengths),
        "padded_tokens": padded_tokens,
        "single_batch_padded_tokens": len(pairs) * (max(lengths) if lengths else 0),
        "threads": torch.get_num_threads(),
        "tokenize_ms": round((t1 - t0) * 1000, 1),
        "forward_ms": round((t2 - t1) * 1000, 1),
        "total_ms": round((t2 - t0) * 1000, 1),
    }
    return scores, stats


def _dtype_name(model) -> Optional[str]:
    """'float16' / 'float32' for a HF model (its .dtype); None when the object has none. Never raises."""
    dtype = getattr(model, "dtype", None)
    return None if dtype is None else str(dtype).replace("torch.", "")


def _format_stats(stats: dict) -> str:
    return " ".join(f"{k}={v}" for k, v in stats.items())


def _load_verifier(device) -> None:
    """Load the NLI model; on failure leave it unset (verification fails closed), never stop start-up."""
    global nli_tokenizer, nli_model, nli_entail_idx
    try:
        logger.info(f"Loading NLI verifier {NLI_MODEL}...")
        tok = AutoTokenizer.from_pretrained(NLI_MODEL)
        model = AutoModelForSequenceClassification.from_pretrained(NLI_MODEL)
        model.to(device)
        model.eval()
        idx = nli.entailment_index(model)
        nli.verify_pairs(tok, model, [("warm-up claim.", "Warm-up passage sentence one. Warm-up passage sentence two.")], idx)
        nli_tokenizer, nli_model, nli_entail_idx = tok, model, idx
        logger.info(f"NLI verifier loaded on {device}")
    except Exception as e:
        logger.error(f"NLI verifier unavailable ({e}); /internal/verify will answer 503")


@app.on_event("startup")
def load_models():
    global embedder, reranker_tokenizer, reranker_model
    threads_before = torch.get_num_threads()
    torch.set_num_threads(_torch_threads())
    logger.info(f"torch threads: {threads_before} -> {torch.get_num_threads()}")
    logger.info(f"Loading embedding model {config.embedding_model} on device...")
    embedder = BGEEmbedder(model_name=config.embedding_model)
    logger.info(f"Model loaded successfully on {embedder.device}")
    _load_verifier(embedder.device)

    try:
        logger.info("Loading Cross-Encoder Reranker BAAI/bge-reranker-base...")
        reranker_tokenizer = AutoTokenizer.from_pretrained("BAAI/bge-reranker-base")
        reranker_model = AutoModelForSequenceClassification.from_pretrained("BAAI/bge-reranker-base")
        # Same device as the embedder (MPS/CUDA/CPU). Left on CPU it scored 20 pairs in ~2.3 s on Apple
        # silicon, most of the /v1/ask latency budget. ADR-0020: fp16 on MPS/CUDA (same eval ranking, about a
        # quarter faster); fp32 on CPU, where fp16 is slower. score_pairs casts logits to fp32 before the sigmoid.
        reranker_model.to(embedder.device)
        if rerank_fp16(embedder.device):
            reranker_model.half()
        reranker_model.eval()
        logger.info(f"Cross-Encoder Reranker loaded successfully on {embedder.device} ({_dtype_name(reranker_model)})!")
    except Exception as e:
        reranker_tokenizer = reranker_model = None  # no partial load: no cross-encoder means /internal/rerank 503s
        logger.error(f"Warning: Failed to load cross-encoder ({e}); /internal/rerank will answer 503")
        return

    try:
        # Warm-up so the first real request doesn't pay one-time kernel/allocator setup costs.
        _, stats = score_pairs(reranker_tokenizer, reranker_model, "warm-up query",
                               ["warm-up passage " * n for n in (8, 64, 256)])
        logger.info(f"rerank warm-up {_format_stats(stats)}")
    except Exception as e:
        logger.warning(f"rerank warm-up failed ({e}); continuing")


class EmbedRequest(BaseModel):
    texts: List[str]
    is_query: bool = False


class EmbedResponse(BaseModel):
    vectors: List[List[float]]
    dim: int


class RerankRequest(BaseModel):
    query: str
    passages: List[str]


class RerankResponse(BaseModel):
    scores: List[float]


class VerifyPair(BaseModel):
    claim: str
    passage: str


class VerifyRequest(BaseModel):
    pairs: List[VerifyPair]


class VerifyResponse(BaseModel):
    scores: List[float]
    model: str


@app.get("/healthz")
def healthz():
    return {"status": "ok", "device": embedder.device if embedder else "uninitialized", "reranker": reranker_model is not None,
            "reranker_dtype": _dtype_name(reranker_model) if reranker_model is not None else None,
            "verifier": nli_model is not None}


@app.post("/internal/verify", response_model=VerifyResponse)
def verify_endpoint(req: VerifyRequest):
    """P(entailment) of each claim by its passage (max over sentence windows). No fallback: an unavailable
    verifier is a 503, never a guessed score."""
    if not req.pairs:
        return VerifyResponse(scores=[], model=NLI_MODEL)
    if nli_model is None or nli_tokenizer is None:
        raise HTTPException(status_code=503, detail="NLI verifier not ready")
    try:
        scores, stats = nli.verify_pairs(nli_tokenizer, nli_model, [(p.claim, p.passage) for p in req.pairs], nli_entail_idx)
        logger.info("verify " + " ".join(f"{k}={v}" for k, v in stats.items()))
        return VerifyResponse(scores=scores, model=NLI_MODEL)
    except Exception as e:
        logger.error(f"Error in verify endpoint: {type(e).__name__}")
        raise HTTPException(status_code=500, detail="verification failed")


@app.post("/internal/embed", response_model=EmbedResponse)
def embed_texts_endpoint(req: EmbedRequest):
    if not req.texts:
        return EmbedResponse(vectors=[], dim=768)

    if embedder is None:
        raise HTTPException(status_code=503, detail="Embedder model not ready")

    try:
        vectors = embedder.embed_texts(req.texts, is_query=req.is_query)
        vec_list = [v.tolist() for v in vectors]
        return EmbedResponse(vectors=vec_list, dim=vectors.shape[1])
    except Exception as e:
        logger.error(f"Error in embed endpoint: {e}")
        raise HTTPException(status_code=500, detail=str(e))


@app.post("/internal/rerank", response_model=RerankResponse)
def rerank_endpoint(req: RerankRequest):
    """Cross-encoder scores in input order. No bi-encoder fallback (ADR-0011): without the cross-encoder this is a
    503, so the query service keeps RRF order with no rerank score (ADR-0010) and /v1/ask refuses with
    relevance_unavailable instead of applying the 0.45/0.70 cutoffs to dot products."""
    if not req.passages:
        return RerankResponse(scores=[])
    if reranker_model is None or reranker_tokenizer is None:
        raise HTTPException(status_code=503, detail="Reranker model not ready")
    try:
        scores, stats = score_pairs(reranker_tokenizer, reranker_model, req.query, req.passages)
        logger.info(f"rerank {_format_stats(stats)}")
        return RerankResponse(scores=scores)
    except Exception as e:
        logger.error(f"Error in rerank endpoint: {e}")
        raise HTTPException(status_code=500, detail=str(e))


import ulid
from services.processor.worker import ProcessorWorker
from services.embedder.worker import EmbedderWorker
from shared.events.events import EventEnvelope, TOPIC_PAPERS_DOWNLOADED, TOPIC_PAPERS_CHUNKED

class IngestProcessRequest(BaseModel):
    arxiv_id: str
    version: int = 1
    pdf_storage_key: str

class IngestProcessResponse(BaseModel):
    status: str
    arxiv_id: str
    sections: int
    chunks: int
    embeddings: int

# On-demand ingest workers, built once per process on first use (AI-12). The whole pipeline runs under one lock:
# TokenChunker's tokenizer and the workers are not documented thread-safe, and ingest is one paper per call.
# A failed construction leaves the slot None, so the next request retries.
_ingest_lock = threading.Lock()
_processor_worker = None
_embedder_worker = None


def _ingest_workers():
    """The shared (ProcessorWorker, EmbedderWorker). Call with _ingest_lock held."""
    global _processor_worker, _embedder_worker
    if _processor_worker is None:
        _processor_worker = ProcessorWorker()
    if _embedder_worker is None:
        # Reuse the startup-loaded model; if startup failed to load it, the worker loads its own.
        _embedder_worker = EmbedderWorker(embedder=embedder) if embedder is not None else EmbedderWorker()
    return _processor_worker, _embedder_worker


@app.post("/internal/ingest", response_model=IngestProcessResponse)
def ingest_paper_endpoint(req: IngestProcessRequest):
    with _ingest_lock:
        return _ingest_paper(req)


def _ingest_paper(req: IngestProcessRequest) -> IngestProcessResponse:
    try:
        processor, embedder_worker = _ingest_workers()
        # Step 1: Typography chunking
        download_envelope = EventEnvelope(
            event_id=str(ulid.new()),
            event_type=TOPIC_PAPERS_DOWNLOADED,
            occurred_at="2026-08-24T00:00:00Z",
            paper_id=req.arxiv_id,
            version=req.version,
            attempt=0,
            payload={
                "arxiv_id": req.arxiv_id,
                "version": req.version,
                "pdf_storage_key": req.pdf_storage_key,
            },
        )
        processor.process_message(download_envelope, msg=None)

        # Step 2: GPU Embedding
        import psycopg
        conn = psycopg.connect(config.postgres_url)
        with conn.cursor() as cur:
            cur.execute("SELECT id FROM papers WHERE arxiv_id = %s ORDER BY version DESC LIMIT 1;", (req.arxiv_id,))
            paper_id_row = cur.fetchone()
            p_id = paper_id_row[0] if paper_id_row else None
        conn.close()

        chunk_envelope = EventEnvelope(
            event_id=str(ulid.new()),
            event_type=TOPIC_PAPERS_CHUNKED,
            occurred_at="2026-08-24T00:00:00Z",
            paper_id=req.arxiv_id,
            version=req.version,
            attempt=0,
            payload={
                "arxiv_id": req.arxiv_id,
                "version": req.version,
                "paper_db_id": p_id,
                "chunk_count": 0,
            },
        )
        embedder_worker.process_message(chunk_envelope, msg=None)

        # Query stats
        import psycopg
        conn = psycopg.connect(config.postgres_url)
        with conn.cursor() as cur:
            cur.execute("SELECT id FROM papers WHERE arxiv_id = %s ORDER BY version DESC LIMIT 1;", (req.arxiv_id,))
            paper_id_row = cur.fetchone()
            p_id = paper_id_row[0] if paper_id_row else 0
            cur.execute("SELECT count(*) FROM paper_sections WHERE paper_id = %s;", (p_id,))
            sec_count = cur.fetchone()[0]
            cur.execute("SELECT count(*) FROM paper_chunks WHERE paper_id = %s;", (p_id,))
            chk_count = cur.fetchone()[0]
            cur.execute("SELECT count(*) FROM chunk_embeddings ce JOIN paper_chunks pc ON ce.chunk_id = pc.id WHERE pc.paper_id = %s;", (p_id,))
            emb_count = cur.fetchone()[0]
        conn.close()

        return IngestProcessResponse(
            status="success",
            arxiv_id=req.arxiv_id,
            sections=sec_count,
            chunks=chk_count,
            embeddings=emb_count,
        )
    except Exception as e:
        logger.error(f"Error ingesting paper {req.arxiv_id}: {e}")
        raise HTTPException(status_code=500, detail=str(e))

if __name__ == "__main__":
    import uvicorn
    uvicorn.run(app, host="0.0.0.0", port=8081)
