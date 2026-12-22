//go:build llamacpp

#include "bridge.h"
#include <llama.h>
#include <stdlib.h>
#include <string.h>

struct domour_llama {
    struct llama_model * model;
    struct llama_context * ctx;
    const struct llama_vocab * vocab;
    int32_t n_vocab;
};

void domour_llama_backend_init(void) {
    llama_backend_init();
}

void domour_llama_backend_free(void) {
    llama_backend_free();
}

domour_llama_t* domour_llama_load(const char* model_path, uint32_t n_ctx, int32_t n_threads) {
    struct llama_model_params mparams = llama_model_default_params();
    const char* force_cpu = getenv("DOMOUR_FORCE_CPU");
    if (force_cpu && force_cpu[0] == '1') {
        mparams.n_gpu_layers = 0;
    }
    struct llama_model * model = llama_model_load_from_file(model_path, mparams);
    if (!model) {
        return NULL;
    }

    struct llama_context_params cparams = llama_context_default_params();
    if (n_ctx > 0) {
        cparams.n_ctx = n_ctx;
    }
    if (n_threads > 0) {
        cparams.n_threads = n_threads;
    }
    cparams.flash_attn_type = LLAMA_FLASH_ATTN_TYPE_ENABLED;
    // Dynamically harmonize batch limits with context size without arbitrary hardcoding
    if (cparams.n_batch > cparams.n_ctx) {
        cparams.n_batch = cparams.n_ctx;
    }
    if (cparams.n_ubatch > cparams.n_batch) {
        cparams.n_ubatch = cparams.n_batch;
    }

    struct llama_context * ctx = llama_init_from_model(model, cparams);
    if (!ctx) {
        llama_model_free(model);
        return NULL;
    }

    const struct llama_vocab * vocab = llama_model_get_vocab(model);
    int32_t n_vocab = llama_vocab_n_tokens(vocab);

    domour_llama_t * dl = (domour_llama_t*)malloc(sizeof(domour_llama_t));
    if (!dl) {
        llama_free(ctx);
        llama_model_free(model);
        return NULL;
    }
    dl->model = model;
    dl->ctx = ctx;
    dl->vocab = vocab;
    dl->n_vocab = n_vocab;
    return dl;
}

void domour_llama_free(domour_llama_t* dl) {
    if (!dl) return;
    if (dl->ctx) {
        llama_free(dl->ctx);
        dl->ctx = NULL;
    }
    if (dl->model) {
        llama_model_free(dl->model);
        dl->model = NULL;
    }
    free(dl);
}

int32_t domour_llama_tokenize(domour_llama_t* dl, const char* text, int32_t text_len, int32_t* out_tokens, int32_t max_tokens) {
    if (!dl || !dl->vocab) return -1;
    return llama_tokenize(dl->vocab, text, text_len, (llama_token*)out_tokens, max_tokens, true, true);
}

int32_t domour_llama_token_to_piece(domour_llama_t* dl, int32_t token, char* buf, int32_t max_len) {
    if (!dl || !dl->vocab || !buf || max_len <= 0) return 0;
    int32_t n = llama_token_to_piece(dl->vocab, (llama_token)token, buf, max_len, 0, false);
    if (n < 0) return 0;
    if (n >= max_len) n = max_len - 1;
    buf[n] = '\0';
    return n;
}

int32_t domour_llama_get_vocab_size(domour_llama_t* dl) {
    if (!dl) return 0;
    return dl->n_vocab;
}

int32_t domour_llama_get_eos(domour_llama_t* dl) {
    if (!dl || !dl->vocab) return -1;
    return (int32_t)llama_vocab_eos(dl->vocab);
}

int32_t domour_llama_get_eot(domour_llama_t* dl) {
    if (!dl || !dl->vocab) return -1;
    return (int32_t)llama_vocab_eot(dl->vocab);
}

bool domour_llama_is_eog(domour_llama_t* dl, int32_t token) {
    if (!dl || !dl->vocab || token < 0) return false;
    return llama_vocab_is_eog(dl->vocab, (llama_token)token);
}

int32_t domour_llama_get_arch(domour_llama_t* dl, char* buf, int32_t max_len) {
    if (!dl || !dl->model || !buf || max_len <= 0) return -1;
    return llama_model_meta_val_str(dl->model, "general.architecture", buf, (size_t)max_len);
}

int32_t domour_llama_forward(domour_llama_t* dl, const int32_t* tokens, int32_t n_tokens, const int32_t* marker_indices, int32_t n_markers) {
    if (!dl || !dl->ctx || n_tokens <= 0) return -1;

    // Dynamically query batch size from the runtime context, avoiding hardcoded assumptions
    uint32_t max_batch = llama_n_batch(dl->ctx);
    if (max_batch == 0) {
        max_batch = 512;
    }

    struct llama_batch_ext * batch = llama_batch_ext_init(dl->ctx);
    if (!batch) {
        return -1;
    }

    // Evaluate in sequential chunks of at most max_batch
    for (int32_t i = 0; i < n_tokens; i += (int32_t)max_batch) {
        int32_t n_eval = (n_tokens - i) > (int32_t)max_batch ? (int32_t)max_batch : (n_tokens - i);
        llama_batch_ext_clear(batch);

        for (int32_t j = 0; j < n_eval; j++) {
            int32_t global_idx = i + j;
            int32_t idx = llama_batch_ext_add_token(batch, 0, (llama_token)tokens[global_idx]);
            if (idx < 0) {
                llama_batch_ext_free(batch);
                return idx;
            }
            llama_pos p = (llama_pos)global_idx;
            llama_batch_ext_set_pos(batch, idx, &p);

            bool want_logits = false;
            if (n_markers > 0 && marker_indices) {
                for (int32_t m = 0; m < n_markers; m++) {
                    if (marker_indices[m] == global_idx) {
                        want_logits = true;
                        break;
                    }
                }
            } else if (global_idx == n_tokens - 1) {
                want_logits = true;
            }
            llama_batch_ext_set_output_logits(batch, idx, want_logits);
        }

        int32_t ret = llama_process(dl->ctx, LLAMA_PROCESS_TYPE_DECODE, batch);
        if (ret != 0) {
            llama_batch_ext_free(batch);
            fprintf(stderr, "DOMOUR_DEBUG: llama_process forward failed in chunk [%d..%d) with ret = %d\n", i, i + n_eval, ret);
            return ret;
        }
    }

    llama_batch_ext_free(batch);
    return 0;
}

int32_t domour_llama_decode_step(domour_llama_t* dl, int32_t token, int32_t pos) {
    if (!dl || !dl->ctx) return -1;

    struct llama_batch_ext * batch = llama_batch_ext_init(dl->ctx);
    if (!batch) {
        return -1;
    }

    int32_t idx = llama_batch_ext_add_token(batch, 0, (llama_token)token);
    if (idx < 0) {
        llama_batch_ext_free(batch);
        return idx;
    }
    llama_pos p = (llama_pos)pos;
    llama_batch_ext_set_pos(batch, idx, &p);
    llama_batch_ext_set_output_logits(batch, idx, true); // Always compute logits for the newly sampled token

    int32_t ret = llama_process(dl->ctx, LLAMA_PROCESS_TYPE_DECODE, batch);
    if (ret != 0) {
        fprintf(stderr, "DOMOUR_DEBUG: llama_process step failed with ret = %d\n", ret);
    }
    llama_batch_ext_free(batch);
    return ret;
}

const float* domour_llama_get_logits(domour_llama_t* dl, int32_t idx) {
    if (!dl || !dl->ctx) return NULL;
    return llama_get_logits_ith(dl->ctx, idx);
}

void domour_llama_kv_clear(domour_llama_t* dl) {
    if (!dl || !dl->ctx) return;
    llama_memory_t mem = llama_get_memory(dl->ctx);
    llama_memory_clear(mem, true);
}
