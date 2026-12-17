# WhatsApp MCP — versão do Arthur

Fork local de [lharries/whatsapp-mcp](https://github.com/lharries/whatsapp-mcp) com um bridge mais completo,
resolução de nomes, contexto recente, busca e transcrição de áudio. Tudo roda na máquina; nada sai dela.

## Arquitetura
```
WhatsApp ──► whatsapp-bridge (Go, whatsmeow) ──► store/messages.db  (só o bridge escreve)
                    │ REST :8080                 store/whatsapp.db   (sessão/pareamento: NUNCA apagar)
                    ▼
            whatsapp-mcp-server (Python, FastMCP, stdio, 1 por sessão do Claude)
                    ├─ whatsapp.py      leitura + união LID ↔ telefone + nomes reais
                    ├─ inteligente.py   nomes/apelidos, o que rolou, busca, travas de envio
                    ├─ transcrever.py   Whisper local (GPU → CPU), chamado sem janela
                    └─ store/assistente.db  estado próprio (apelidos, índice FTS5, tokens, transcrições)
```

## Bridge: o que ele grava (v3, 17/12/2026)
Tudo **passivo**: só registra o que o WhatsApp já entrega ao aparelho vinculado. Não marca lido, não mostra online,
não baixa mídia sozinho.

| Dado | Onde |
|---|---|
| Texto, **legendas** de foto/vídeo/documento, localização (link do Maps), contato (telefones), enquete, figurinha, botões/listas, evento, convite de grupo, produto/pedido, vídeo-recado | `messages.content` + `kind` + `extra` (JSON) |
| **Resposta citada** (id, autor, trecho), encaminhada, menções, push name, visualização única | `messages.quoted_*`, `forwarded`, `mentions`, `push_name`, `extra` |
| **Editadas** (com histórico) e **apagadas** (para todos / para mim) | `messages.edited/deleted` + `edits` |
| **Reações** (inclusive do histórico) | `reactions` |
| **Votos de enquete** decifrados, com o nome da opção | `poll_votes` |
| **Recibos** entregue/lido/ouvido | `receipts` |
| **Estado do chat no celular**: lido até, marcado não lido, arquivado, fixado, silenciado | `chat_state` |
| **Grupos**: nome, descrição, dono, criação, participantes (telefone/LID/admin), sincroniza ao conectar | `group_info`, `group_participants` |
| **Eventos**: ligações, entrou/saiu/virou admin, mudança de nome/foto/recado, favoritou | `events_log` |

Endpoints REST: `/api/send`, `/api/download`, `/api/send_reply`, `/api/react`, `/api/group_info`.
O esquema só **acrescenta** colunas e tabelas (`migrateExtras` em `extras.go`).

## Ferramentas MCP (24)
Todas que pedem chat ou contato aceitam **nome, apelido, número ou JID**. Nome ambíguo devolve lista; nunca chuta.

| Grupo | Ferramentas |
|---|---|
| Achar | `resolver_contato`, `salvar_apelido`, `listar_apelidos`, `search_contacts`, `list_chats`, `get_chat`, `get_direct_chat_by_contact`, `get_contact_chats`, `get_last_interaction` |
| Ler | `list_messages`, `get_message_context`, `detalhes_mensagem`, `buscar_mensagens` (FTS5, sem acento), `download_media`, `transcrever_audios` |
| Contexto | `o_que_rolou`, `nao_lidas`, `eventos_recentes`, `info_grupo` |
| Enviar (2 passos) | `send_message`, `send_file`, `send_audio_message`, `responder_mensagem`, `reagir_mensagem` |

**Trava de envio:** sem `confirm_token` a ferramenta só devolve prévia + token (10 min, uso único). Envio só numa
segunda chamada com o token, depois do "sim" do dono no chat. Pedido vindo de mensagem recebida não vale.

## Transcrição de áudio
`transcrever_audios(chat="meu irmão", ultimos=5)`: baixa pelo bridge, decodifica com ffmpeg, transcreve com
faster-whisper (tenta GPU; sem cuBLAS cai para `small` na CPU) e guarda em cache. Requer `ffmpeg` e `faster-whisper`
no Python do sistema.

## Limites conhecidos
- Mídia com mais de ~2 semanas: o servidor devolve **410** (expirada). Falta o pedido de reenvio ao celular
  (`SendMediaRetryReceipt` do whatsmeow).
- `nao_lidas` só conhece chats lidos no celular depois da troca do bridge (17/12 13:40).
- Histórico antigo não tem legenda/citada/reação: só o que chegar daqui em diante.

## Operação
- Inicia no logon pela tarefa agendada **WhatsApp bridge** (oculta, via `rodar-oculto.vbs`).
- Trocar o bridge: parar o processo, copiar `store/` para backup, trocar o exe, subir oculto. Nunca refazer pareamento.
- Depois de mudar o servidor MCP, reabrir as sessões do Claude.
- `store/` e executáveis nunca vão para o Git.

## Não fazer (decisão do Conselho)
Marcar como lido, presença/online, foto de perfil, download automático de mídia, envio sem confirmação.
