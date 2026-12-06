package api

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/hieumai1507/hpay-backend/internal/qr"
	"github.com/hieumai1507/hpay-backend/internal/transfer"
	"github.com/hieumai1507/hpay-backend/internal/wallet"
)

type TransferHandler struct {
	svc       *transfer.Service
	walletSvc *wallet.Service
	qrSvc     *qr.Service
}

func NewTransferHandler(svc *transfer.Service, walletSvc *wallet.Service, qrSvc *qr.Service) *TransferHandler {
	return &TransferHandler{svc: svc, walletSvc: walletSvc, qrSvc: qrSvc}
}

func (h *TransferHandler) FeePreview(c *gin.Context) {
	amount, err := strconv.ParseInt(c.Query("amount"), 10, 64)
	if err != nil {
		respondValidation(c, "amount must be an integer (cents)")
		return
	}
	feeAmt, total, err := h.svc.FeePreview(c.Request.Context(), mustUserID(c), amount)
	if err != nil {
		respondErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"amount": amount, "fee": feeAmt, "total": total})
}

// Timeline reuses ownership enforcement from wallet.Detail (404 if not yours).
func (h *TransferHandler) Timeline(c *gin.Context) {
	txn, err := h.walletSvc.DetailRaw(c.Request.Context(), mustUserID(c), c.Param("refCode"))
	if err != nil {
		respondErr(c, err)
		return
	}
	tl, err := h.svc.TimelineFor(c.Request.Context(), txn.ID)
	if err != nil {
		respondErr(c, err)
		return
	}
	c.JSON(http.StatusOK, tl)
}
