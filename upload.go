package wopan

import (
	"context"
	"fmt"
	"io"
	"math/rand"
	"strconv"
	"time"
)

type Upload2COption struct {
	OnProgress func(current, total int64)
	Ctx        context.Context
	RetryTimes int
	OnRetry    func(err error, fileName string, partIndex int64, finishedSize int64)
	// OnPartDone reports the wall-clock time of each completed part, so a caller
	// can tell a slow network apart from slow bookkeeping around the upload.
	OnPartDone func(partIndex, partSize int64, elapsed time.Duration)
}

type Upload2CFile struct {
	Name        string
	Size        int64
	Content     io.Reader
	ContentType string
}

type Upload2CResp struct {
	Code string `json:"code"`
	Data struct {
		Fid string `json:"fid"`
	} `json:"data"`
	Msg string `json:"msg"`
}

func (w *WoClient) Upload2C(spaceType string, file Upload2CFile, targetDirId string, familyId string, opt Upload2COption) (string, error) {
	zoneURL := DefaultZoneURL
	w.zoneURLOnce.Do(func() {
		_ = w.InitZoneURL()
	})
	if w.ZoneURL != "" {
		zoneURL = w.ZoneURL
	}
	batchNo := time.Now().Format("20060102150405")
	fileInfo := Json{
		"spaceType":   spaceType,
		"directoryId": targetDirId,
		"batchNo":     batchNo,
		"fileName":    file.Name,
		"fileSize":    file.Size,
		"fileType":    w.GetFileType(file.Name),
	}
	if spaceType == SpaceTypeFamily && familyId != "" {
		fileInfo["familyId"] = familyId
	}
	if spaceType == SpaceTypePrivate {
		if w.psToken == "" {
			return "", ErrInvalidPsToken
		}
		fileInfo["psToken"] = w.psToken
	}
	fileInfoStr, err := w.EncryptParam(ChannelWoHome, fileInfo)
	if err != nil {
		return "", err
	}
	uploadURL := zoneURL + "/openapi/client/" + KeyUpload2C
	// Ceiling division: truncating meant a 30 MiB file was announced as 3 parts
	// (8+8+14 MiB), so the last request carried a part larger than the declared
	// size and the server had to re-derive the layout.
	totalPart := (file.Size + DefaultPartSize - 1) / DefaultPartSize
	if totalPart == 0 {
		totalPart = 1
	}
	formData := map[string]string{
		"uniqueId":    strconv.FormatInt(time.Now().UnixMilli(), 10) + "_" + randomChars(6),
		"accessToken": w.accessToken,
		"fileName":    file.Name,
		"psToken":     "undefined",
		"fileSize":    strconv.FormatInt(file.Size, 10),
		"totalPart":   strconv.FormatInt(totalPart, 10),
		"channel":     ChannelWoCloud,
		"directoryId": targetDirId,
		"fileInfo":    fileInfoStr,
		//partSize: 8388608
		//partIndex: 7
		//file: (binary)
	}
	var resp Upload2CResp
	var fid string
	var finishedSize int64 = 0
	for partIndex := int64(1); partIndex <= totalPart; partIndex++ {
		if opt.Ctx != nil {
			select {
			case <-opt.Ctx.Done():
				return "", opt.Ctx.Err()
			default:
			}
		}
		partSize := DefaultPartSize
		if partIndex == totalPart {
			partSize = file.Size - finishedSize
		}
		formData["partSize"] = strconv.FormatInt(partSize, 10)
		formData["partIndex"] = strconv.FormatInt(partIndex, 10)
		partStarted := time.Now()
		err := w.uploadPart(opt.Ctx, uploadURL, file, formData, partIndex, partSize, &resp)
		if err != nil {
			for i := 0; i < opt.RetryTimes; i++ {
				if opt.OnRetry != nil {
					opt.OnRetry(err, file.Name, partIndex, finishedSize)
				}
				// Rewinding needs a seekable source; a plain io.Reader (the
				// v0.1.x contract) cannot be retried and reports the original
				// error instead of silently sending a truncated part.
				seeker, ok := file.Content.(io.Seeker)
				if !ok {
					return "", err
				}
				if _, serr := seeker.Seek(finishedSize, io.SeekStart); serr != nil {
					return "", serr
				}
				err = w.uploadPart(opt.Ctx, uploadURL, file, formData, partIndex, partSize, &resp)
				if err == nil {
					break
				}
			}
			if err != nil {
				return "", err
			}
		}
		if resp.Data.Fid != "" {
			fid = resp.Data.Fid
		}
		if opt.OnPartDone != nil {
			opt.OnPartDone(partIndex, partSize, time.Since(partStarted))
		}
		finishedSize += partSize
		if opt.OnProgress != nil {
			opt.OnProgress(finishedSize, file.Size)
		}
	}
	return fid, nil
}

func (w *WoClient) uploadPart(ctx context.Context, uploadURL string, file Upload2CFile, formData map[string]string, partIndex int64, partSize int64, resp *Upload2CResp) error {
	req := w.NewRequest().
		SetResult(resp).
		ForceContentType("application/json;charset=UTF-8").
		SetHeaders(map[string]string{
			"Origin":     "https://pan.wo.cn",
			"Referer":    "https://pan.wo.cn/",
			"User-Agent": w.ua,
		}).
		SetMultipartFormData(formData).
		SetMultipartField("file", file.Name, file.ContentType, io.LimitReader(file.Content, partSize))
	if ctx != nil {
		req.SetContext(ctx)
	}
	res, err := req.Post(uploadURL)

	if err != nil {
		return err
	}
	if res.IsError() {
		return fmt.Errorf("partIndex: %d, failed to upload2C with http status: %d, body: %s", partIndex, res.StatusCode(), res.String())
	}
	if resp.Code != "0000" {
		return fmt.Errorf("partIndex: %d, failed to upload2C with code: %s, msg: %s", partIndex, resp.Code, resp.Msg)
	}
	return nil
}

func (w *WoClient) Upload2CPersonal(file Upload2CFile, targetDirId string, opt Upload2COption) (string, error) {
	return w.Upload2C(SpaceTypePersonal, file, targetDirId, "", opt)
}

func (w *WoClient) Upload2CFamily(file Upload2CFile, targetDirId string, familyId string, opt Upload2COption) (string, error) {
	return w.Upload2C(SpaceTypeFamily, file, targetDirId, familyId, opt)
}

func randomChars(length int) string {
	const charset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	result := make([]byte, length)
	for i := range result {
		result[i] = charset[rand.Intn(len(charset))]
	}
	return string(result)
}
